/*
 * zb 状态条前端脚本（2026-11-25 场景兼容 v3）：由 asar 注入 loader 从 zb serve
 * 拉取（?t=Date.now() 禁缓存），样式/逻辑更新零 asar 输入框下导航触碰。
 *
 * 挂载策略 v3（用户拍板「优先放胶囊并列位置」）：链式形态 toolbar → flow → pill，
 * 每 tick 从头评估、只在形态切换时重写 css（ByteRax 教训：旧形态内联声明必须清）：
 *   - toolbar（首选）：挂锚点内 [data-composer-leading-content] 插件槽末尾——
 *     ZCode 工具行 group/toolbar 的前置胶囊簇（+ 按钮/完全访问 pill/扩展 span），
 *     gap-1/items-center 自动对齐既有胶囊，三指标紧凑不换行（用户确认空间足够）。
 *     本机 asar 渲染 bundle grep 实证该槽存在（styles-D2WmIVpU.js）。
 *   - flow（次选）：锚点内部末尾自占一行（锚点=w-full/max-w-2xl 宽度容器，
 *     asar bundle 实证），扁平无底色继承宿主文字色。
 *   - pill（兜底）：直挂 body 的 fixed 胶囊（直挂 body 无 transform 祖先，
 *     fixed 回到视口基准；旧版挂在 composer 内 fixed 被带 transform 祖先劫持
 *     包含块——2026-11-25 截图实证胶囊贴 composer 区而非视口底），按宿主文字色
 *     亮度自适应亮暗两套底色；每 10s 回试 toolbar→flow 链。
 *
 * 交互：点击状态条弹出详情浮层（生成速度/首字延迟/上下文/缓存命中/数据时刻，
 * 同页数据源 /api/statusbar/summary 缓存），点外/Esc/再点收起。
 *
 * 不变量（zb Web UI 事故教训）：
 *   - 终值同步直写 textContent——IAB webview 节流态 requestAnimationFrame
 *     不触发（2026-09-11 用量页全空事故根因），禁依赖 rAF/动画承载正确性；
 *   - 隐身用 visibility:hidden 保布局盒（display:none 会让 rect 度量恒 0
 *     误判，且 pre-data/fail-hide 共用此机制）；
 *   - 数据服务不可达/连续失败→隐身不删元素，恢复即重现；
 *   - React 重渲染清掉节点→轮询循环内检测重挂（自愈）；
 *   - 热更新两阶段：新实例入口不杀旧实例，start() 成功才算换代、失败回滚
 *     复活旧实例——任意时刻恰一个实例在跑（见 boot）。
 */
(function () {
  'use strict';

  // 热更新两阶段（T3.5 加固）：入口只捕获上一实例句柄与自身 build id，不
  // dispose——旧实例的生死押在新实例 start() 成功上（boot：先 dispose 旧、
  // 新实例起不来再 resume 旧）。入口即杀旧＝新实例初始化抛错时旧实例已死、
  // 新实例没起来，UI 消失且无法自愈。BUILD＝服务端在响应首行写入的
  // window.__ZB_BUILD__（显式 build id；旧做法对自身全文另取一次算指纹，
  // 那次取回与实际执行的内容存在竞态）。
  var prev = (window.__ZB_EPOCH__ && typeof window.__ZB_EPOCH__.dispose === 'function') ? window.__ZB_EPOCH__ : null;
  var BUILD = (typeof window.__ZB_BUILD__ === 'string') ? window.__ZB_BUILD__ : '';

  var PORT = (window.__ZB_PORT__ || 7900);
  var BASE = 'http://127.0.0.1:' + PORT;
  var BAR_ID = 'zb-statusbar';
  var POP_ID = 'zb-statusbar-pop';
  var ANCHOR_SEL = '.chat-composer-region';
  var LEAD_SEL = '[data-composer-leading-content]';
  var SIDE_ID = 'zb-side-btn';
  var SIDE_SEL = '[data-testid="sidebar-primary-navigation"]';
  var HOT_SCRIPT_ID = 'zb-hot-script';
  var TICK_MS = 1000;        // summary 轮询 + 锚点重试/自愈周期
  var CONFIG_MS = 10000;     // 样式配置拉取周期
  var HOT_MS = 60000;        // 自热更新巡检周期（build id 比对；也是首启失败的重取间隔）
  var FAIL_HIDE_AFTER = 5;   // 连续失败 N 次→隐身
  var FLOW_BAD_AFTER = 2;    // 形态 rect 不可见连续 N 次→降级 pill
  var PILL_RETRY_EVERY = 10; // pill 兜底态每 N tick（≈10s）回试 toolbar→flow 链

  var bar = null;      // div#zb-statusbar（隐身时保留不删）
  var refs = null;     // 四个值 span（speed/ctx/cache/turns，直接写 textContent 的唯一入口）
  var failCnt = 0;
  var shown = false;   // 首次成功拉到数据前 visibility:hidden（防空条闪烁）
  var cfg = null;
  var mode = '';       // 'toolbar' | 'flow' | 'pill'
  var flowBad = 0;     // 形态 rect 不可见连续计数
  var tickN = 0;
  var lastSummary = null; // 最近一次 summary 载荷（点击详情浮层数据源）
  var pop = null;         // 详情浮层（点击状态条切换）
  var sideBtn = null;     // 左侧栏 zb 按钮（容器/参考按钮缺失=常态，静默重试）
  var disposed = false;   // 换代标记：disposed 后所有定时/fetch 回调短路
  var tickTimer = 0;      // tick 链式 setTimeout id（dispose 统一清）
  var cfgTimer = 0;       // configTick 链式 setTimeout id
  var hotTimer = 0;       // 热更新巡检 setInterval id
  var retryTimer = 0;     // 首启失败且无可复活旧实例时的重取定时器 id（dispose 统一清）
  var flashTimer = 0;     // 侧栏按钮「zb 未运行」闪现后的恢复定时器 id（dispose 统一清）

  // 流内底座（次选形态）：无背景/边框/阴影/定位——继承宿主底色与文字色；
  // visibility 由 setVis 单独置（保布局盒）。
  var FLOW_CSS = 'position:static;display:flex;align-items:center;width:100%;'
    + 'margin:0;padding:6px 14px 2px;background:transparent;border:0;'
    + 'box-shadow:none;border-radius:0;pointer-events:auto;user-select:none;';
  // 工具行并列形态（首选）：零装饰行内 chip，融入 leading-content 的 gap-1/
  // items-center 节奏；可点击（详情浮层）。
  var TOOLBAR_CSS = 'position:static;display:flex;align-items:center;margin:0;'
    + 'padding:0;background:transparent;border:0;box-shadow:none;border-radius:0;'
    + 'pointer-events:auto;user-select:none;cursor:default;';
  // 兜底胶囊两态：公共定位段 PILL_FIX + 亮暗底色段（亮度判主题见 pickPillCss）。
  var PILL_FIX = 'position:fixed;left:12px;bottom:4px;z-index:99999;display:flex;'
    + 'align-items:center;pointer-events:auto;user-select:none;cursor:default;'
    + '-webkit-backdrop-filter:blur(6px);backdrop-filter:blur(6px);'
    + 'border-radius:6px;padding:2px 10px;';
  var PILL_DARK = PILL_FIX + 'background:rgba(10,12,16,0.55);border:0;'
    + 'box-shadow:0 1px 6px rgba(0,0,0,0.35);color:#e8eaf0;';
  var PILL_LIGHT = PILL_FIX + 'background:rgba(255,255,255,0.78);'
    + 'border:1px solid rgba(0,0,0,0.08);'
    + 'box-shadow:0 1px 6px rgba(0,0,0,0.12);color:#3a4150;';
  // 详情浮层：面板底两态（亮暗自适应），位置/字号运行时补。
  var POP_BASE = 'position:fixed;z-index:100000;display:block;pointer-events:auto;'
    + 'user-select:none;min-width:200px;max-width:320px;border-radius:8px;padding:10px 14px;';
  var POP_DARK = 'background:rgba(16,19,26,0.92);border:1px solid rgba(255,255,255,0.10);'
    + 'box-shadow:0 4px 18px rgba(0,0,0,0.45);color:#e8eaf0;';
  var POP_LIGHT = 'background:rgba(255,255,255,0.95);border:1px solid rgba(0,0,0,0.10);'
    + 'box-shadow:0 4px 18px rgba(0,0,0,0.15);color:#2a3040;';

  function mkSpan(parent, text) {
    var s = document.createElement('span');
    s.style.whiteSpace = 'nowrap';
    s.textContent = text;
    parent.appendChild(s);
    return s;
  }

  // pickDark 判宿主主题（body 文字色亮度 ≥140=亮主题）。启发式只用于兜底
  // pill/pop 底色选择；主形态零启发式。
  function pickDark() {
    // ZCode 主题语义（T11 dbg2 真机闭环定案）：深色=html 带 data-theme
    // attribute（dbg2 实证浅色时 attribute 被**移除**而非设 "light"，
    // dtHosts 浅色=0/深色=1:HTML）；dark class 与 attribute 同步。
    // 无任何标记（无 attribute 且无 dark class）=浅色，禁再猜。
    try {
      var de = document.documentElement;
      var t = de.getAttribute('data-theme');
      if (t === 'dark') return true;
      if (t === 'light') return false;
      if (de.classList && de.classList.contains('dark')) return true;
      return false;
    } catch (e) { /* 落 OS 级兜底 */ }
    try { return window.matchMedia('(prefers-color-scheme: dark)').matches; } catch (e) {}
    return false;
  }

  // popTheme 是浮层当前主题应取的样式段（每 tick 重读，主题切换 ≤1s 跟随）。
  function popTheme() {
    return pickDark() ? POP_DARK : POP_LIGHT;
  }

  function createBar() {
    var b = document.createElement('div');
    b.id = BAR_ID;
    b.style.cssText = TOOLBAR_CSS + 'visibility:hidden;';
    b.addEventListener('click', togglePop);
    refs = {
      speed: mkSpan(b, ''),
      dot1: mkSpan(b, '·'),
      ctx: mkSpan(b, ''),
      dot2: mkSpan(b, '·'),
      cache: mkSpan(b, ''),
      dot3: mkSpan(b, '·'),
      turns: mkSpan(b, '')
    };
    closePop();
    return b;
  }

  // applyModeCss 形态切换整体重写 cssText（旧形态内联残留必须清零），
  // 并保持 shown 态与配置。
  function applyModeCss() {
    var base;
    if (mode === 'pill') base = pickDark() ? PILL_DARK : PILL_LIGHT;
    else if (mode === 'flow') base = FLOW_CSS;
    else base = TOOLBAR_CSS;
    bar.style.cssText = base + (shown ? 'visibility:visible;' : 'visibility:hidden;');
    applyConfig();
  }

  function mountToolbar(row) {
    if (!bar || !bar.isConnected) bar = createBar();
    if (bar.parentNode !== row) row.appendChild(bar);
    if (mode !== 'toolbar') { mode = 'toolbar'; applyModeCss(); }
  }

  function mountFlow(anchor) {
    if (!bar || !bar.isConnected) bar = createBar();
    if (bar.parentNode !== anchor) anchor.appendChild(bar); // 流内末尾自占一行
    if (mode !== 'flow') { mode = 'flow'; applyModeCss(); }
  }

  function mountPill() {
    if (!bar || !bar.isConnected) bar = createBar();
    if (bar.parentNode !== document.body) document.body.appendChild(bar);
    if (mode !== 'pill') { mode = 'pill'; flowBad = 0; applyModeCss(); }
  }

  // barVisible 判当前形态结构可用：被 overflow 裁剪/零尺寸=结构异常。
  // visibility:hidden 不影响 rect（布局盒仍在）。
  function barVisible() {
    var r = bar.getBoundingClientRect();
    return r.height >= 8 && r.width >= 40;
  }

  // ensureBar 链式形态评估（toolbar→flow→pill，每 tick 从头评估；形态只在
  // 挂载点变化时迁移，css 只在形态切换时重写）。返回 anchor 元素（truthy）
  // 供 tick 复用读 data-session-id（避免二次 querySelector）；返回 false=
  // 本 tick 不出条也不请求（锚点缺失或整体隐藏态，绝不计入 flowBad——合法
  // 隐藏≠结构异常）。
  function ensureBar() {
    var anchor = document.querySelector(ANCHOR_SEL);
    if (!anchor) { setVis(false); return false; }
    var ar = anchor.getBoundingClientRect();
    if (ar.width < 40 && ar.height < 10) return false;
    if (mode === 'pill' && tickN % PILL_RETRY_EVERY !== 0) return anchor;
    var row = anchor.querySelector(LEAD_SEL);
    if (row) {
      mountToolbar(row);
      if (barVisible()) { flowBad = 0; return anchor; }
    }
    mountFlow(anchor);
    if (barVisible()) { flowBad = 0; return anchor; }
    flowBad++;
    if (flowBad >= FLOW_BAD_AFTER) mountPill();
    return anchor;
  }

  // readSid 读会话 pane root 的 data-session-id（值语义 t??"draft"，asar
  // bundle 实证）。合法且非 draft 才透传给 summary（?sid= 精准会话）；
  // 读不到/draft/任何异常（closest 失败/属性漂移）→ null，绝不抛错，
  // 服务端自然回落焦点三档。closest 自带向上语义，从锚点起一次调用即达
  // pane root；anchor 由 tick 传入（复用 ensureBar 查询结果）。
  function readSid(anchor) {
    try {
      if (!anchor || !anchor.closest) return null;
      var host = anchor.closest('[data-session-id]');
      var v = host && host.getAttribute('data-session-id');
      if (!v || v === 'draft') return null;
      return v;
    } catch (e) { return null; }
  }

  function setVis(vis) {
    shown = vis;
    if (!bar) return;
    bar.style.visibility = vis ? 'visible' : 'hidden';
  }

  function fmtHuman(n) {
    if (typeof n !== 'number' || !isFinite(n)) return '–';
    if (n < 1000) return String(n);
    var v = n, unit = 'K';
    if (v >= 1e6) { v = v / 1e6; unit = 'M'; } else { v = v / 1e3; }
    var t = v.toFixed(1);
    if (t.slice(-2) === '.0') t = t.slice(0, -2);
    return t + unit;
  }

  function esc(s) {
    return String(s).replace(/[&<>"]/g, function (ch) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[ch];
    });
  }

  // ---------- 插话气泡灰显保留与回合末清理（2026-12-07）＋ 闲时段 ----------
  // 数据面都在 summary：
  //   - steer_consumed＝本会话「已被模型读到」的插话 id 清单（服务端四条件，
  //     含「注入后确有主线完成请求」这条红线）；
  //   - steer_injected_at＝id→注入时刻（ms），正文基线与「已送达」时刻来源；
  //   - steer_drain_at＝本会话最近一条 promoted sendText 行的 time_updated
  //     （ms），回合边界信号（回合末引擎 auto-drain／用户发新消息即 promote
  //     都会产生；0＝无信号，旧服务端无该字段恒 0，不参与边沿比较）；
  //   - off_peak_running＝本会话是否挂着 running 闲时票（服务端按 sid 缓存 10s）。
  //
  // 行为（2026-12-07 用户拍板方案 A）：插话被模型读到后不再立即点删，先灰显
  // 保留（class+右上角「已送达 HH:MM」overlay 角标，正文零位移；ZCode
  // re-render 会重建气泡 DOM，故每 tick 对清单内、基线匹配的气泡幂等重打标记）；
  // 回合边界（steer_drain_at 值变化）才批量点删「上一 tick 起已标记∧基线匹配
  // ∧按钮可用」的气泡。脚本重载后首个 tick 只记 drain 基线不清理（防误删）。
  // 不变量：
  //   ① id 先过白名单正则再拼选择器（清单来自本机服务端，仍不信任其形态）；
  //   ② 气泡的 data-session-id 必须等于清单所属会话——多窗口/多 pane 绝不碰
  //      别的会话的气泡；不等＝跳过（不点也不记完成）；
  //   ③ 同 id 至多点 8 次或自首次点击起 2 分钟，超出放弃；
  //   ④ 元素不存在＝已移除，记完成（之后不再查）；
  //   ⑤ 本段任何异常静默、不波及其余 tick 逻辑；dispose 后在途回调不再点；
  //   ⑥ 注入后被改过的气泡不删也不灰显（正文时间基线比对，见 steerBaseline）；
  //      无基线不删不灰显。
  var STEER_MAX_TRIES = 8;             // 同 id 点击上限（点了没反应如 revision stale，防无限点）
  var STEER_GIVEUP_MS = 2 * 60 * 1000; // 自首次点击起的放弃时限
  // 插话 id 形态白名单（真库实测 42 位：字母前缀_8 位 hex-UUID），与后端清单
  // 的 id 白名单同值。
  var STEER_ID_RE = /^[A-Za-z0-9_-]{1,64}$/;
  // 灰显标记：class+属性双写（宿主 re-render 可能只抹其一）；角标是正文列
  // 末尾的独立流式行（2026-12-07 真机反馈：右上角 overlay 会压住气泡自带的
  // 操作按钮，改为流式布局零重叠）。
  var STEER_MARK_CLASS = 'zb-steer-delivered';
  var STEER_MARK_ATTR = 'data-zb-steer-delivered';
  var STEER_BADGE_CLASS = 'zb-steer-badge-row';
  var STEER_BADGE_LEGACY = 'data-zb-steer-badge'; // 旧版 overlay 角标，只用于清理/迁移
  var STEER_STYLE_ID = 'zb-steer-delivered-style';
  var STEER_STYLE = '.zb-steer-delivered{opacity:.55;filter:grayscale(1)}'
    + '.zb-steer-badge-row{font-size:11px;line-height:1.4;margin-top:2px;'
    + 'opacity:.6;white-space:nowrap}';
  var steerDone = Object.create(null);    // 已处理完的 id（已消失／不存在／放弃）
  var steerTries = Object.create(null);   // 进行中 id → {n 已点次数, first 首次点击时刻}
  var steerPending = Object.create(null); // drain 边沿确定的待清 id（上一 tick 起已标记才进）
  var steerLastDrain = null;              // 上一 tick 的 steer_drain_at；null=尚未取到基线
  var steerLastDrainSid = null;           // 该基线所属会话；切会话即重置基线，不跨会话比较
  var steerLastTurn = null;               // 上一 tick 的 last_turn_at（回合真正完成时间）；null=尚无基线
  var steerLastTurnSid = null;            // 该基线所属会话；切会话即重置基线，不跨会话比较

  function steerGiveUp(id) {
    steerDone[id] = 1;
    delete steerTries[id];
    delete steerPending[id];
  }

  function steerEnsureStyle() {
    try {
      if (document.getElementById && document.getElementById(STEER_STYLE_ID)) return;
      var st = document.createElement('style');
      st.setAttribute('id', STEER_STYLE_ID);
      st.textContent = STEER_STYLE;
      var head = document.head || document.documentElement;
      if (head) head.appendChild(st);
    } catch (eStyle) { /* 样式注入失败仍可标记（只是没有灰显观感） */ }
  }

  function steerBadgeOf(el) {
    if (!el.querySelector) return null;
    return el.querySelector('.' + STEER_BADGE_CLASS) || el.querySelector('[' + STEER_BADGE_LEGACY + ']');
  }

  function steerMarked(el) {
    return !!(el.getAttribute(STEER_MARK_ATTR) && steerBadgeOf(el));
  }

  function steerUnmark(el) {
    try {
      if (el.classList) el.classList.remove(STEER_MARK_CLASS);
      el.removeAttribute(STEER_MARK_ATTR);
      var sels = ['.' + STEER_BADGE_CLASS, '[' + STEER_BADGE_LEGACY + ']'];
      for (var s = 0; s < sels.length; s++) {
        var badges = el.querySelectorAll ? el.querySelectorAll(sels[s]) : [];
        for (var i = 0; i < badges.length; i++) {
          if (badges[i].parentNode) badges[i].parentNode.removeChild(badges[i]);
        }
      }
    } catch (eUnmark) { /* 静默：摘标记失败不得波及其他 tick 逻辑 */ }
  }

  // steerClock 把注入时刻 ms 格式化成本地 HH:MM；非法→空串（角标只写「已送达」）。
  function steerClock(ms) {
    if (typeof ms !== 'number' || !isFinite(ms)) return '';
    var d = new Date(ms);
    if (isNaN(d.getTime())) return '';
    var p2 = function (n) { return n < 10 ? '0' + n : '' + n; };
    return p2(d.getHours()) + ':' + p2(d.getMinutes());
  }

  // steerMark 幂等重打灰显标记：class/属性缺失（re-render 重建）即补；角标
  // 追加到正文列（span.flex-col）末尾的独立流式行，已有则只更新文字、不重复
  // 建。旧版 overlay 角标（2026-12-07 首版）一律清除：热更替后残留会压住
  // 气泡自带的操作按钮。
  function steerMark(el, injAt) {
    steerEnsureStyle();
    if (el.classList) el.classList.add(STEER_MARK_CLASS);
    el.setAttribute(STEER_MARK_ATTR, '1');
    var col = el.querySelector ? el.querySelector('span.flex-col') : null;
    var legacies = el.querySelectorAll ? el.querySelectorAll('[' + STEER_BADGE_LEGACY + ']') : [];
    for (var k = 0; k < legacies.length; k++) {
      if (legacies[k].parentNode) legacies[k].parentNode.removeChild(legacies[k]);
    }
    var b = steerBadgeOf(el);
    if (b && (!b.classList || !b.classList.contains(STEER_BADGE_CLASS) || (col && b.parentNode !== col))) {
      if (b.parentNode) b.parentNode.removeChild(b);
      b = null;
    }
    var hhmm = steerClock(injAt);
    var txt = '已送达' + (hhmm ? ' ' + hhmm : '');
    if (!b) {
      b = document.createElement('div');
      if (b.classList) b.classList.add(STEER_BADGE_CLASS);
      else b.setAttribute('class', STEER_BADGE_CLASS);
      b.textContent = txt;
      var host = col || el;
      if (host.appendChild) host.appendChild(b);
    } else if (b.textContent !== txt) {
      b.textContent = txt;
    }
  }

  // 注入后被编辑的识别（2026-11-26 引擎取证）：注入后再编辑气泡，引擎只改
  // 内存项（id 不变），落库语句只更新 status='admitted' 的行，库里查不到
  // 「被改过」；不比对就会把用户改写后的气泡点掉＝静默丢输入。做法：服务端
  // 下发每条的注入时刻（steer_injected_at，ms），注入侧每 tick 给本会话每个
  // 气泡的正文拍快照（只在文本变化时记一个变化点）；基线＝「注入时刻及
  // 之前」的最后一个变化点，当前正文≠基线＝注入后被改过（文本/附件/引用）
  // →不删（留给回合末原有流程）。气泡显示的是引擎变换后的文本
  // （visibleContent），与服务端原文不可比，所以只能自比。
  //   - 首拍晚于注入（真库 315 条实测：排队→注入不足 1.5s 的约 6%）：首拍落在
  //     注入后 STEER_EDIT_GRACE_MS 内仍算基线——编辑要开编辑器、改、保存，
  //     1.5s 内完不成；再晚＝不知道首拍时是否已改过→不删。
  //   - 服务端没给注入时刻（旧服务端）：只有「自首拍从未变过」可证明未改。
  //   - 快照取正文列（li 内 span.flex-col：正文＋引用＋附件名），不含按钮区
  //     （「立即发送」等按钮的出现不该被当成编辑）；找不到正文列退回整个 li
  //     （多认不漏认：多认只会少删）。空白全部剔除后再比。
  var STEER_EDIT_GRACE_MS = 1500;          // 首拍晚于注入的宽限
  var STEER_HIST_MAX_PTS = 8;              // 每 id 保留的变化点上限（留最近的）
  var STEER_HIST_MAX_ID = 200;             // 快照表 id 上限（多会话切换会累积）
  var STEER_HIST_IDLE_MS = 10 * 60 * 1000; // 气泡消失后快照再留 10 分钟
  var steerHist = Object.create(null);     // id → {lastSeen, overflow, pts:[{at, text}]}

  // steerWithoutBadges 临时摘除 node 内的角标节点后执行 fn（读正文），finally
  // 恢复原节点：角标不得进正文基线——否则打标后基线失配会被误判「用户编辑」
  // 而永不清理（本次改流式角标后的隐藏雷）。新版 class 与旧版 attr 一并摘。
  function steerWithoutBadges(node, fn) {
    var badges = [];
    var add = function (sel) {
      if (!node.querySelectorAll) return;
      var list = node.querySelectorAll(sel);
      for (var i = 0; i < list.length; i++) {
        if (badges.indexOf(list[i]) < 0) badges.push(list[i]);
      }
    };
    add('.' + STEER_BADGE_CLASS);
    add('[' + STEER_BADGE_LEGACY + ']');
    var parents = [];
    for (var i = 0; i < badges.length; i++) {
      parents.push(badges[i].parentNode);
      if (badges[i].parentNode) badges[i].parentNode.removeChild(badges[i]);
    }
    try {
      return fn();
    } finally {
      for (var j = 0; j < badges.length; j++) {
        if (parents[j]) parents[j].appendChild(badges[j]);
      }
    }
  }

  function steerBodyText(el) {
    var col = el.querySelector('span.flex-col');
    var node = col || el; // 找不到正文列时退回整个 li（多认不漏认）
    // 采样与比对前必须剔除自家角标（流式行＋旧版 overlay），否则角标文字会
    // 进基线：打标后每拍正文多一段「已送达 HH:MM」→误判被编辑→永不清理。
    return steerWithoutBadges(node, function () {
      return (node.textContent || '').replace(/\s+/g, '');
    });
  }

  // steerSnapshots 给本会话当前在 DOM 里的气泡拍快照（先清过期项再拍：已消失
  // 超时的气泡若以同 id 重现，按新气泡重拍，不被旧快照顶替）。
  function steerSnapshots(sid, now) {
    for (var k0 in steerHist) {
      if (now - steerHist[k0].lastSeen > STEER_HIST_IDLE_MS) delete steerHist[k0];
    }
    var live = document.querySelectorAll('li[data-queue-item-id]');
    for (var i = 0; i < live.length; i++) {
      var el = live[i], id = el.getAttribute('data-queue-item-id');
      if (!id || !STEER_ID_RE.test(id)) continue;
      var host = el.closest ? el.closest('[data-session-id]') : null;
      if (!host || host.getAttribute('data-session-id') !== sid) continue; // 别的会话的气泡
      var text = steerBodyText(el), h = steerHist[id];
      if (!h) {
        var keys = Object.keys(steerHist);
        if (keys.length >= STEER_HIST_MAX_ID) { // 到顶：删最久未见的
          var oldest = keys[0];
          for (var k = 1; k < keys.length; k++) {
            if (steerHist[keys[k]].lastSeen < steerHist[oldest].lastSeen) oldest = keys[k];
          }
          delete steerHist[oldest];
        }
        h = steerHist[id] = { lastSeen: now, overflow: false, pts: [] };
      }
      h.lastSeen = now;
      var last = h.pts[h.pts.length - 1];
      if (!last || last.text !== text) {
        h.pts.push({ at: now, text: text });
        if (h.pts.length > STEER_HIST_MAX_PTS) { h.pts.shift(); h.overflow = true; }
      }
    }
  }

  // steerBaseline 取 id 在注入时刻的正文；null＝无基线（调用方不删）。
  function steerBaseline(id, injAt) {
    var h = steerHist[id];
    if (!h || !h.pts.length) return null;
    if (typeof injAt !== 'number' || !isFinite(injAt)) {
      return h.pts.length === 1 ? h.pts[0].text : null; // 无注入时刻：从未变过才可证明
    }
    if (h.pts[0].at > injAt) { // 没有注入前的变化点
      if (h.overflow) return null; // 首拍已被挤出，无从判断
      return h.pts[0].at <= injAt + STEER_EDIT_GRACE_MS ? h.pts[0].text : null;
    }
    for (var i = h.pts.length - 1; i >= 0; i--) {
      if (h.pts[i].at <= injAt) return h.pts[i].text;
    }
    return null;
  }

  // steerArmDrain 在 drain 边沿挑出本批待清 id：上一 tick 起已标记（保证用户
  // 至少看过一拍灰显）∧ 基线仍匹配（未被编辑）∧ 属于本会话。本 tick 新进
  // 清单的气泡不算——标记 pass 在清理之后跑，本 tick 新标记的下一边界才可清。
  function steerArmDrain(list, sid, ats) {
    for (var i = 0; i < list.length; i++) {
      var id = list[i];
      if (typeof id !== 'string' || !STEER_ID_RE.test(id) || steerDone[id]) continue;
      var el = document.querySelector('li[data-queue-item-id="' + id + '"]');
      if (!el) { steerGiveUp(id); continue; } // 元素不存在＝已移除
      var host = el.closest ? el.closest('[data-session-id]') : null;
      if (!host || host.getAttribute('data-session-id') !== sid) continue; // 不是本会话的气泡
      if (!steerMarked(el)) continue; // 未灰显过：等下一个回合边界
      var base = steerBaseline(id, ats ? ats[id] : undefined);
      if (base === null || steerBodyText(el) !== base) continue; // 编辑过：永不自动删
      steerPending[id] = 1;
    }
  }

  // steerCleanPending 逐 tick 消费待清集合：点删沿用原流程（次数/时限/按钮
  // 可用门槛），失败下个 tick 重试；编辑/无基线/元素消失一律出集合并放弃。
  function steerCleanPending(sid, ats, now) {
    for (var id in steerPending) {
      if (steerDone[id]) { delete steerPending[id]; continue; }
      var t = steerTries[id];
      if (t && now - t.first >= STEER_GIVEUP_MS) { steerGiveUp(id); continue; } // 超时放弃
      var el = document.querySelector('li[data-queue-item-id="' + id + '"]');
      if (!el) { steerGiveUp(id); continue; } // 元素不存在＝已移除
      var host = el.closest ? el.closest('[data-session-id]') : null;
      if (!host || host.getAttribute('data-session-id') !== sid) { delete steerPending[id]; continue; } // 切会话
      var base = steerBaseline(id, ats ? ats[id] : undefined);
      if (base === null || steerBodyText(el) !== base) { // 点删前最后一次基线核对
        steerUnmark(el);
        steerGiveUp(id);
        continue;
      }
      var btn = el.querySelector('[data-testid="v4-queue-item-delete-' + id + '"]') ||
        el.querySelector('button[data-testid*="queue-item-delete"]');
      if (!btn || btn.disabled || btn.getAttribute('aria-disabled') === 'true') continue; // 派发中/编辑中：等下个 tick
      if (!t) t = steerTries[id] = { n: 0, first: now };
      t.n++;
      btn.click();
      if (t.n >= STEER_MAX_TRIES) steerGiveUp(id); // 点满仍挂着：放弃
    }
  }

  // steerSweep 每次成功拿到 summary 后由 render 调一次；sid＝清单所属会话
  // （readSid 现读，读不到/draft＝null 直接返回）。
  function steerSweep(j, sid) {
    try {
      if (disposed || !sid || !j) return;
      var now = Date.now();
      steerSnapshots(sid, now); // 先拍后判：快照不依赖清单字段在不在（旧服务端也要有基线）；
                                // 本 tick 的变化点记在 now，不会早于注入时刻
      if (!Array.isArray(j.steer_consumed)) return;
      var list = j.steer_consumed;
      var ats = j.steer_injected_at && typeof j.steer_injected_at === 'object' ? j.steer_injected_at : null;
      // 回合边界：同会话内值变化且非首 tick 才武装清理；先清上一 tick 起
      // 就灰显的，再标记本 tick 新进清单的（同 tick 不删，至少可见一拍）。
      // drain 基线按会话隔离：切到别的会话后的首个 tick 只记该会话基线。
      // 0＝无信号（查询失败/无 promoted 行）：不参与比较也不更新基线——
      // 否则 0→T 首拍恢复会被当变化（绕过首 tick 基线）、T→0 瞬断成伪边沿。
      var drain = (typeof j.steer_drain_at === 'number' && isFinite(j.steer_drain_at)) ? j.steer_drain_at : 0;
      if (drain > 0) {
        var crossed = steerLastDrainSid === sid && steerLastDrain !== null && drain !== steerLastDrain;
        steerLastDrainSid = sid;
        steerLastDrain = drain;
        if (crossed) steerArmDrain(list, sid, ats);
      }
      // 回合结束边界：last_turn_at（回合真正完成的时刻）在同会话内变化才武装
      // 清理（与 steer_drain_at 同款边沿，按 sid 隔离基线）。不用 turn_running：
      // 它是「最后 promoted 消息 15 分钟内」的猜测，长回合会误报 false 误删仍在
      // 运行的气泡。last_turn_at 仅在 sid 精确分支可信（turns/requests 为数字）；
      // 回落焦点分支这两项为 null（last_turn_at 是别的会话的时间），旧服务端也
      // 没有——此时忽略 last_turn_at 且不更新基线（避免回落拍污染基线），
      // 等下一个满足条件的 tick 重建基线。
      var turnExact = typeof j.turns === 'number' && typeof j.requests === 'number';
      var turnEnd = (turnExact && typeof j.last_turn_at === 'string') ? j.last_turn_at : '';
      if (turnEnd) {
        var turnCrossed = steerLastTurnSid === sid && steerLastTurn !== null && turnEnd !== steerLastTurn;
        steerLastTurnSid = sid;
        steerLastTurn = turnEnd;
        if (turnCrossed) steerArmDrain(list, sid, ats);
      }
      if (Object.keys(steerPending).length) steerCleanPending(sid, ats, now);
      for (var i = 0; i < list.length; i++) {
        var id = list[i];
        if (typeof id !== 'string' || !STEER_ID_RE.test(id) || steerDone[id]) continue;
        var el = document.querySelector('li[data-queue-item-id="' + id + '"]');
        if (!el) { steerGiveUp(id); continue; } // 元素不存在＝已移除
        var host = el.closest ? el.closest('[data-session-id]') : null;
        if (!host || host.getAttribute('data-session-id') !== sid) continue; // 不是本会话的气泡
        var base = steerBaseline(id, ats ? ats[id] : undefined);
        if (base === null || steerBodyText(el) !== base) { // 无基线/注入后被改过：不灰显不删
          steerUnmark(el);
          steerGiveUp(id);
          continue;
        }
        steerMark(el, ats ? ats[id] : undefined);
      }
    } catch (e) { /* 静默：本段异常禁波及其余 tick 逻辑 */ }
  }

  var OFFPEAK_LABEL = '闲时';
  var OFFPEAK_TEXT = '闲时任务运行中：此时插话，任务剩余部分将改走本地套餐';
  // 琥珀色两态：深色主题取亮一档、浅色取暗一档。现有胶囊各段不单独取色
  // （继承 bar 文字色），标记色要跳出继承，故按 pickDark 判主题——与
  // pill/pop 底色同一判法，每 tick 重取以跟随主题切换。
  var OFFPEAK_DARK = '#d97706';
  var OFFPEAK_LIGHT = '#b45309';

  function offPeakColor() {
    return pickDark() ? OFFPEAK_DARK : OFFPEAK_LIGHT;
  }

  // renderOffPeak 闲时段（任务 2）：仅 summary.off_peak_running === true 渲染；
  // false／字段缺失／非布尔＝整段连同前置分隔点隐藏（旧服务端亦然）。段与
  // 分隔点挂 bar 末尾，首次渲染时懒建并记在 refs 上（bar 被宿主挪走后
  // createBar 重建 refs，自然跟着重建）。运行中另给整条 bar 挂 title，
  // 悬停任意位置都能看到代价提示。
  function renderOffPeak(j) {
    if (!refs.opdot) {
      refs.opdot = mkSpan(bar, '·');
      refs.op = mkSpan(bar, OFFPEAK_LABEL);
      refs.op.title = OFFPEAK_TEXT;
    }
    var on = !!(j && j.off_peak_running === true);
    refs.op.style.display = on ? '' : 'none';
    refs.opdot.style.display = on ? '' : 'none';
    if (!on) {
      if (bar.title) bar.removeAttribute('title');
      return;
    }
    refs.op.style.color = offPeakColor();
    bar.title = OFFPEAK_TEXT;
  }

  // render 终值同步直写（无 rAF/异步插值）；j 形状见 /api/statusbar/summary。
  // sid 是请求发出时捕获的会话（tick 闭包透传），不是响应到达时现读：清单与
  // drain 都由服务端按该 sid 查出，响应在途切会话时若现读，会把 A 的 drain
  // 值记成 B 的基线→下一拍伪边沿误清 B 的气泡。
  function render(j, sid) {
    if (disposed) return; // 换代竞态：dispose 后 pending fetch 禁再建 UI（防双 bar）
    var anchor = ensureBar();
    if (!anchor) return;
    lastSummary = j;
    // 失败徽标段（2026-12-08）：计数来自 summary 标量；curSid 记请求时捕获的
    // sid（徽标点击立即拉列表用，禁响应到达时现读）。
    curSid = sid;
    renderFail(j);
    renderOffPeak(j);
    // 插话气泡灰显/清理只认请求 sid：气泡归属仍逐条校验 data-session-id
    // （别的会话的清单 id 即使同名也不碰）。两段各自吞异常，render 其余逻辑
    // 不受影响。
    steerSweep(j, sid);
    var tok = (typeof j.tok_s === 'number' && isFinite(j.tok_s))
      ? j.tok_s.toFixed(1) : '–';
    refs.speed.textContent = '⚡ ' + tok + ' tok/s';
    refs.ctx.textContent = fmtCtx(j);
    refs.cache.textContent = (typeof j.cache_hit_pct === 'number' && isFinite(j.cache_hit_pct))
      ? j.cache_hit_pct.toFixed(1) + '%' : '–';
    // 轮次段（T4）：turns/requests 任一缺失（三档回落恒 null）→整段连同
    // 分隔点隐藏，不留空壳。数字十进制直拼，无千分位。
    var tv = (typeof j.turns === 'number' && typeof j.requests === 'number')
      ? j.turns + '轮 ' + j.requests + '次' : '';
    refs.turns.textContent = tv;
    tv = tv === '' ? 'none' : '';
    refs.turns.style.display = tv;
    refs.dot3.style.display = tv;
    setVis(true);
    refreshPop(); // 浮层开着时跟随刷新（数据 1s 节奏）
  }

  function applyConfig() {
    if (!bar || !cfg) return;
    // color 空串=auto：不设即继承宿主文字色（亮暗自适应）；非空=显式覆盖
    bar.style.color = cfg.color || '';
    if (cfg.font_family) bar.style.fontFamily = cfg.font_family;
    if (typeof cfg.font_size === 'number') bar.style.fontSize = cfg.font_size + 'px';
    if (typeof cfg.gap === 'number') bar.style.columnGap = cfg.gap + 'px';
    if (typeof cfg.letter_spacing === 'number') bar.style.letterSpacing = cfg.letter_spacing + 'px';
  }

  // ---------- 详情浮层（点击状态条切换；点外/Esc/再点收起） ----------

  function popOutside(ev) {
    if (pop && !pop.contains(ev.target) && !(bar && bar.contains(ev.target))) closePop();
  }
  function popKey(ev) { if (ev.key === 'Escape') closePop(); }

  function closePop() {
    if (pop && pop.parentNode) pop.parentNode.removeChild(pop);
    pop = null;
    document.removeEventListener('click', popOutside, true);
    document.removeEventListener('keydown', popKey, true);
    window.removeEventListener('resize', closePop);
  }

  // 时间显示：今天=HH:MM:SS，跨天=MM-DD HH:MM:SS（null/非法→'–'）。
  function fmtClock(iso) {
    if (!iso) return '–';
    var d = new Date(iso);
    if (isNaN(d.getTime())) return '–';
    var p2 = function (n) { return n < 10 ? '0' + n : '' + n; };
    var t = p2(d.getHours()) + ':' + p2(d.getMinutes()) + ':' + p2(d.getSeconds());
    var now = new Date();
    if (d.getFullYear() !== now.getFullYear() || d.getMonth() !== now.getMonth() ||
        d.getDate() !== now.getDate()) {
      t = p2(d.getMonth() + 1) + '-' + p2(d.getDate()) + ' ' + t;
    }
    return t;
  }

  // 上下文显示：`100K` 或带窗口百分比 `100K (57.3%)`（1 位小数，用户拍板
  // T8；context_window 缺失→不显示百分比，fail-open 不猜窗口）。
  function fmtCtx(j) {
    var base = fmtHuman(j.ctx_tokens);
    if (typeof j.context_window === 'number' && j.context_window > 0 &&
        typeof j.ctx_tokens === 'number' && j.ctx_tokens > 0) {
      base += ' (' + (j.ctx_tokens / j.context_window * 100).toFixed(1) + '%)';
    }
    return base;
  }

  function popHTML() {
    var j = lastSummary || {};
    // 字号受 /statusbar 设置页 font_size 驱动（T10）：数据行=fs-1、标题=
    // fs-2、脚注=fs-3（默认 16 → 15/14/13，与硬编码期观感等效）。
    var fs = uiFontSize();
    var tok = (typeof j.tok_s === 'number' && isFinite(j.tok_s))
      ? j.tok_s.toFixed(1) : '–';
    var ttft = (typeof j.ttft_ms === 'number' && isFinite(j.ttft_ms))
      ? String(j.ttft_ms) : '–';
    var cache = (typeof j.cache_hit_pct === 'number' && isFinite(j.cache_hit_pct))
      ? j.cache_hit_pct.toFixed(1) + '%' : '–';
    return '<div style="font-size:' + (fs - 2) + 'px;opacity:.65;margin-bottom:6px">zb 状态条 · 当前会话</div>' +
      '<div style="display:grid;grid-template-columns:auto auto;column-gap:14px;row-gap:4px;font-size:' + (fs - 1) + 'px">' +
      '<span style="opacity:.75">生成速度</span><b>' + tok + ' tok/s</b>' +
      '<span style="opacity:.75">首字延迟</span><b>' + ttft + ' ms</b>' +
      '<span style="opacity:.75">上下文</span><b>' + fmtCtx(j) + ' tokens</b>' +
      '<span style="opacity:.75">缓存命中</span><b>' + cache + '</b>' +
      '<span style="opacity:.75">会话开始</span><b>' + esc(fmtClock(j.session_started_at)) + '</b>' +
      '<span style="opacity:.75">末轮会话</span><b>' + esc(fmtClock(j.last_turn_started_at) +
        (j.turn_running === true ? ' -' : ' - ' + fmtClock(j.last_turn_at))) + '</b>' +
      '<span style="opacity:.75">数据时刻</span><b>' + esc(fmtClock(j.updated_at)) + '</b>' +
      '</div>' +
      // 闲时代价提示行（任务 2）：仅 off_peak_running === true 出现；文案与
      // 琥珀色同胶囊段（OFFPEAK_TEXT／offPeakColor，静态无插值）。
      (j.off_peak_running === true
        ? '<div style="font-size:' + (fs - 1) + 'px;color:' + offPeakColor() + ';margin-top:6px">' + OFFPEAK_TEXT + '</div>'
        : '') +
      '<div style="font-size:' + (fs - 3) + 'px;opacity:.5;margin-top:6px">速度/首字/上下文=最近完成请求 · 缓存/轮次=会话累计 · 时间为本地'
      + (BUILD ? ' · build ' + BUILD.slice(0, 8) : '') + '</div>'; // 行末 build 短码：真机一眼读出线上版本
  }

  function positionPop() {
    if (!pop || !bar) return;
    var br = bar.getBoundingClientRect();
    var pr = pop.getBoundingClientRect();
    var left = br.left;
    if (left + pr.width > window.innerWidth - 8) left = window.innerWidth - pr.width - 8;
    if (left < 8) left = 8;
    pop.style.left = left + 'px';
    pop.style.bottom = (window.innerHeight - br.top + 6) + 'px';
  }

  function refreshPop() {
    if (!pop || !pop.isConnected) return;
    // cssText 重置会清掉 font-family——主题与字体每 tick 一并重设（T8/T10）。
    pop.style.cssText = POP_BASE + popTheme() +
      (cfg && cfg.font_family ? 'font-family:' + cfg.font_family + ';' : '');
    pop.innerHTML = popHTML();
    positionPop();
  }

  function togglePop(ev) {
    if (ev) { ev.stopPropagation(); ev.preventDefault(); }
    if (pop && pop.isConnected) { closePop(); return; }
    if (!bar || !bar.isConnected) return;
    // 双向互斥：失败浮层开着时点状态条先收它——否则两面板叠放，且失败浮层
    // 继续每秒拉列表（空轮询）。
    closeFailPop();
    pop = document.createElement('div');
    pop.id = POP_ID;
    pop.style.cssText = POP_BASE + popTheme();
    if (cfg && cfg.font_family) pop.style.fontFamily = cfg.font_family;
    pop.innerHTML = popHTML();
    document.body.appendChild(pop);
    positionPop();
    document.addEventListener('click', popOutside, true);
    document.addEventListener('keydown', popKey, true);
    window.addEventListener('resize', closePop);
  }

  // ---------- 失败请求徽标与浮层（2026-12-08） ----------
  // summary 只带标量 fail_count/fail_last_at（0=无失败）；点击「⚠ N」开独立
  // 浮层，打开期间每 tick 拉 /api/statusbar/failures?sid= 取列表。口径与
  // 服务端同源：当前会话＋直接子会话、模型请求失败/重试前失败尝试/工具调用
  // 失败、排除闲时哨兵与取消；kind 区分 model/tool（工具行显示「工具 <名>」）。
  // 不变量：
  //   ① error_message 来自第三方 provider（工具错误文本同走此路径），是
  //      **不可信文本**——一律 createElement+textContent 渲染，本段禁用
  //      innerHTML（XSS 红线，结构断言见 statusbarjs_test.go）；
  //   ② 徽标 N=0 整段（含前置分隔点）隐藏；徽标点击 stopPropagation，不触
  //      发整条 bar 的详情浮层；
  //   ③ 仅浮层打开时拉列表（无合法 sid 视为空列表），拉取失败显示
  //      「(状态条服务未响应)」，空列表显示「无失败记录」；
  //   ④ 同 (kind, agent, error_type, message) 聚合为一行「×N」：服务端按
  //      started_at DESC 下发，故组内首次出现的时刻即最新（末次）时间；
  //   ⑤ 面板 position:fixed 不参与流布局、无入场动画（终值同步直写不变量）；
  //   ⑥ dispose/徽标消失即收浮层；在途响应按序号丢弃（防旧列表覆盖新列表）。
  var FAIL_POP_ID = 'zb-statusbar-fail-pop';
  var FAIL_STYLE_ID = 'zb-statusbar-fail-style';

  // uiFontSize 设置页 font_size 的统一取法（状态条/两个浮层同源；T10 口径：
  // ≥8 才认，缺省 16）。失败浮层内部类用 em 相对这根等比缩放；闭包内函数
  // 声明提升，popHTML（主详情浮层）同用此根。
  function uiFontSize() {
    return (cfg && typeof cfg.font_size === 'number' && cfg.font_size >= 8)
      ? cfg.font_size : 16;
  }
  var FAIL_MAX_MSG = 500; // 单条错误全文展示上限（超出截断+…；真机样本 max 192）
  var failPop = null;     // 失败浮层（打开时才存在）
  var failRows = null;    // 最近一次列表（null=尚未拉到）
  var failErr = false;    // 最近一次拉取失败标记
  var failSeq = 0;        // 在途请求序号：只认最新一次响应
  var failTotal = 0;      // summary 的全量失败数（徽标 N／浮层「共 X 条」来源）
  var failStamp = '';     // 上次渲染的内容签名（未变不重建 DOM，保滚动/选区）
  var failStyleStamp = ''; // 上次样式签名（未变不重设 cssText，不打断拖选）
  var curSid = null;      // 最近一次 render 的请求 sid（徽标点击立即拉取用）

  // 徽标用琥珀警示色（与闲时段同源，每 tick 重取跟随主题）；面板只定排版，
  // 亮暗底色仍走 POP_BASE+popTheme（与主详情浮层同一判法）。
  // 字号口径（真机反馈 12-13）：报错正文与状态条本体同为 1em（设置页
  // font_size，状态条本体同源）；头部时间/类型行同字号，仅用透明度分层；
  // 说明行略小。禁再对正文做 0.75/0.69 这类缩字号。
  var FAIL_STYLE = '.zb-sb-fail{white-space:nowrap;cursor:pointer}'
    + '.zb-sb-fail-pop{max-height:min(60vh,320px);overflow-y:auto;overflow-x:hidden;'
    + 'white-space:normal;user-select:text;-webkit-user-select:text}'
    + '.zb-sb-fail-top{display:flex;align-items:center;justify-content:space-between;gap:8px}'
    + '.zb-sb-fail-note{font-size:0.85em;opacity:.65;padding:2px 0}'
    + '.zb-sb-fail-row{padding:5px 0;border-top:1px solid rgba(128,128,128,0.25)}'
    + '.zb-sb-fail-head{display:flex;align-items:center;gap:8px;font-size:1em;opacity:.8;margin-bottom:2px}'
    + '.zb-sb-fail-head-text{flex:1;min-width:0}'
    + '.zb-sb-fail-msg{font-size:1em;white-space:pre-wrap;word-break:break-word}'
    + '.zb-sb-fail-copy{flex:none;padding:0 6px;font-size:0.85em;line-height:1.5;'
    + 'border:1px solid rgba(128,128,128,0.4);border-radius:4px;background:transparent;'
    + 'color:inherit;opacity:.75;cursor:pointer;user-select:none;-webkit-user-select:none}';

  function failEnsureStyle() {
    try {
      if (document.getElementById && document.getElementById(FAIL_STYLE_ID)) return;
      var st = document.createElement('style');
      st.setAttribute('id', FAIL_STYLE_ID);
      st.textContent = FAIL_STYLE;
      var head = document.head || document.documentElement;
      if (head) head.appendChild(st);
    } catch (eStyle) { /* 样式注入失败仍可弹层（只是没有排版观感） */ }
  }

  // failN 从 summary 取失败数（非数字/负/non-finite→0，fail-open 隐藏）。
  function failN(j) {
    var n = j ? j.fail_count : 0;
    return (typeof n === 'number' && isFinite(n) && n > 0) ? Math.floor(n) : 0;
  }

  // renderFail 失败徽标段：N=0 整段隐藏（含分隔点）；徽标懒建挂在 bar 末尾
  // （bar 被宿主挪走后 createBar 重建 refs，自然跟着重建）。
  function renderFail(j) {
    if (!refs) return;
    if (!refs.faildot) {
      refs.faildot = mkSpan(bar, '·');
      refs.fail = mkSpan(bar, '');
      refs.fail.className = 'zb-sb-fail';
      refs.fail.style.cursor = 'pointer';
      refs.fail.setAttribute('title', '失败详情（点击查看）');
      refs.fail.addEventListener('click', onFailClick);
    }
    var n = failN(j);
    failTotal = n;
    // fail_last_at 消费点：徽标 title 直接给出最近失败时刻（列表要点击才拉，
    // 悬停即能判断「是不是刚才这波」；0=无失败不追加）。
    var last = (j && typeof j.fail_last_at === 'number' && isFinite(j.fail_last_at))
      ? j.fail_last_at : 0;
    refs.fail.title = '失败详情（点击查看）' +
      (last > 0 ? ' · 最近失败 ' + failHHMM(last) : '');
    var on = n > 0;
    refs.fail.style.color = offPeakColor(); // 琥珀警示色（主题自适应）
    refs.fail.textContent = on ? '⚠ ' + n : '';
    refs.fail.style.display = on ? '' : 'none';
    refs.faildot.style.display = on ? '' : 'none';
    if (!on && failPop) closeFailPop(); // 失败清零/切会话：浮层数据已失效
  }

  // failHHMM 是失败行时间显示（本地时区 HH:MM；非法→'–'）。
  function failHHMM(ms) {
    if (typeof ms !== 'number' || !isFinite(ms)) return '–';
    var d = new Date(ms);
    if (isNaN(d.getTime())) return '–';
    var p2 = function (v) { return v < 10 ? '0' + v : '' + v; };
    return p2(d.getHours()) + ':' + p2(d.getMinutes());
  }

  // failAgent 去掉引擎给子代理会话加的 zcode- 前缀（显示更短；空值占位）。
  function failAgent(a) {
    var s = (typeof a === 'string') ? a.replace(/^zcode-/, '') : '';
    return s === '' ? '–' : s;
  }

  // failTrunc 截断错误全文（纯长度限制；不解释/不改写第三方文本）。
  function failTrunc(s) {
    var t = (typeof s === 'string') ? s : '';
    return t.length > FAIL_MAX_MSG ? t.slice(0, FAIL_MAX_MSG) + '…' : t;
  }

  // failGroupText 是单组失败的可复制纯文本（与浮层显示同构：头行＋全文，
  // 组间空行分隔）。复制是给用户拿去搜索/反馈的，内容与界面逐字一致。
  function failGroupText(g) {
    var parts = [failHHMM(g.at), g.kind === 'tool' ? '工具 ' + g.agent : g.agent];
    if (g.type) parts.push(g.type);
    if (g.n > 1) parts.push('×' + g.n);
    return parts.join(' · ') + '\n' + (failTrunc(g.msg) || '（无错误信息）');
  }

  // failGroupsText 是「复制全部」的纯文本（当前列表按显示顺序聚合）。
  function failGroupsText() {
    if (failErr || !failRows) return '';
    var gs = failGroup(failRows), out = [];
    for (var i = 0; i < gs.length; i++) out.push(failGroupText(gs[i]));
    return out.join('\n\n');
  }

  // failCopyFallback 用隐藏 textarea + execCommand 兜底（宿主拦快捷键/
  // clipboard API 不可用的环境）；任何环节失败都静默返回 false。
  function failCopyFallback(text) {
    try {
      if (!document.createElement || !document.body || !document.execCommand) return false;
      var ta = document.createElement('textarea');
      ta.value = text;
      ta.style.cssText = 'position:fixed;left:-9999px;top:0;opacity:0;';
      document.body.appendChild(ta);
      if (ta.select) ta.select();
      var okCopy = document.execCommand('copy');
      document.body.removeChild(ta);
      return !!okCopy;
    } catch (eCopy) { return false; }
  }

  // failCopy 先走异步剪贴板，失败/不可用再同步兜底。返回“已发起”而非最终
  // 结果（异步结果无法同步回传；失败时按钮文案由超时路径覆盖）。
  function failCopy(text) {
    if (!text) return false;
    try {
      if (typeof navigator !== 'undefined' && navigator.clipboard &&
        typeof navigator.clipboard.writeText === 'function') {
        navigator.clipboard.writeText(text).catch(function () { failCopyFallback(text); });
        return true;
      }
    } catch (eClip) { /* 落同步兜底 */ }
    return failCopyFallback(text);
  }

  // failCopyBtn 建一个复制按钮（点击取文本→复制→1.5s 内回显结果）。
  function failCopyBtn(getText) {
    var b = document.createElement('button');
    b.type = 'button';
    b.className = 'zb-sb-fail-copy';
    b.textContent = '复制';
    b.addEventListener('click', function (ev) {
      if (ev) { ev.stopPropagation(); ev.preventDefault(); }
      var okCopy = failCopy(getText());
      b.textContent = okCopy ? '已复制' : '复制失败';
      setTimeout(function () { if (b.parentNode) b.textContent = '复制'; }, 1500);
    });
    return b;
  }

  // failGroup 按 (kind,agent,error_type,message) 聚合（服务端新在前：组内首个
  // 出现的 started_at 即末次时刻）。kind 取 "tool"/"model"（缺省按 model 兼容
  // 旧响应）；聚合键带 kind 前缀，防模型失败与工具失败同文案跨来源误合并。
  function failGroup(list) {
    var out = [], idx = Object.create(null);
    for (var i = 0; i < list.length; i++) {
      var r = list[i];
      if (!r || typeof r !== 'object') continue; // 畸形行静默跳过
      var kind = (r.kind === 'tool') ? 'tool' : 'model';
      var agent = failAgent(r.agent);
      var type = (typeof r.error_type === 'string') ? r.error_type : '';
      var msg = (typeof r.error_message === 'string') ? r.error_message : '';
      var key = kind + '\u0000' + agent + '\u0000' + type + '\u0000' + msg;
      var g = idx[key];
      if (!g) {
        g = idx[key] = { at: r.started_at, kind: kind, agent: agent, type: type, msg: msg, n: 0 };
        out.push(g);
      }
      g.n++;
    }
    return out;
  }

  // failNoteEl 建一行说明文字（空态/错误态/计数共用）。
  function failNoteEl(text) {
    var d = document.createElement('div');
    d.className = 'zb-sb-fail-note';
    d.textContent = text;
    return d;
  }

  // failRowEl 建一行失败记录（createElement+textContent，禁 innerHTML：
  // error_message 是第三方不可信文本）。
  function failRowEl(g) {
    var row = document.createElement('div');
    row.className = 'zb-sb-fail-row';
    var head = document.createElement('div');
    head.className = 'zb-sb-fail-head';
    var parts = [failHHMM(g.at), g.kind === 'tool' ? '工具 ' + g.agent : g.agent];
    if (g.type) parts.push(g.type);
    if (g.n > 1) parts.push('×' + g.n); // 时刻只印一次（行首＝组内最新一次）
    var headText = document.createElement('span');
    headText.className = 'zb-sb-fail-head-text';
    headText.textContent = parts.join(' · ');
    head.appendChild(headText);
    head.appendChild(failCopyBtn(function () { return failGroupText(g); }));
    row.appendChild(head);
    var msg = document.createElement('div');
    msg.className = 'zb-sb-fail-msg';
    msg.textContent = failTrunc(g.msg) || '（无错误信息）';
    row.appendChild(msg);
    return row;
  }

  // failSig 内容签名：三态＋全量总数＋聚合行序列。每 tick 数据未变时签名
  // 相同→不重建 DOM（每秒重建会毁滚动位置与用户选区，「可复制」名存实亡）。
  function failSig() {
    if (failErr) return 'err\u0001' + failTotal;
    if (!failRows) return 'wait\u0001' + failTotal;
    var gs = failGroup(failRows);
    var s = 'list\u0001' + failTotal + '\u0001' + failRows.length;
    for (var i = 0; i < gs.length; i++) {
      s += '\u0001' + gs[i].at + '\u0002' + gs[i].kind + '\u0002' + gs[i].agent
        + '\u0002' + gs[i].type + '\u0002' + gs[i].msg + '\u0002' + gs[i].n;
    }
    return s;
  }

  // renderFailPop 重建浮层内容（只在浮层打开时调用；三态：拉取失败/空/列表）。
  // 签名未变直接返回；重建前后保存/恢复 scrollTop。
  function renderFailPop() {
    if (!failPop || !failPop.parentNode) return;
    var sig = failSig();
    if (sig === failStamp) return;
    failStamp = sig;
    var keepTop = failPop.scrollTop || 0;
    while (failPop.children.length) failPop.removeChild(failPop.children[0]);
    var top = document.createElement('div');
    top.className = 'zb-sb-fail-top';
    var topNote = document.createElement('span');
    topNote.className = 'zb-sb-fail-note';
    topNote.textContent = 'zb 状态条 · 失败详情（当前会话＋子代理）';
    top.appendChild(topNote);
    if (!failErr && failRows && failGroup(failRows).length) {
      top.appendChild(failCopyBtn(failGroupsText)); // 无内容不显示（避免点了必失败）
    }
    failPop.appendChild(top);
    if (failErr) {
      failPop.appendChild(failNoteEl('(状态条服务未响应)'));
    } else if (!failRows) {
      failPop.appendChild(failNoteEl('拉取中…'));
    } else {
      // 「共 X 条」取 summary 的 fail_count（全量），列表只有最近 50 条——
      // 两个数字语义不同，文案写明。
      var total = failTotal > failRows.length ? failTotal : failRows.length;
      failPop.appendChild(failNoteEl('显示最近 ' + failRows.length + ' 条（共 ' + total + ' 条）'));
      var groups = failGroup(failRows);
      if (!groups.length) {
        failPop.appendChild(failNoteEl('无失败记录'));
      } else {
        for (var i = 0; i < groups.length; i++) failPop.appendChild(failRowEl(groups[i]));
        failPop.appendChild(failNoteEl('同一条错误聚合显示 ×N · 时间为本地 · 可选中复制'));
      }
    }
    if (keepTop) failPop.scrollTop = keepTop; // 重建不把用户滚回顶部
  }

  function positionFailPop() {
    if (!failPop || !bar) return;
    var br = bar.getBoundingClientRect();
    var pr = failPop.getBoundingClientRect();
    var left = br.left;
    if (left + pr.width > window.innerWidth - 8) left = window.innerWidth - pr.width - 8;
    if (left < 8) left = 8;
    failPop.style.left = left + 'px';
    failPop.style.bottom = (window.innerHeight - br.top + 6) + 'px';
  }

  // failApplyStyle 只在主题/字号/字体变化时重设面板样式——每 tick 重设
  // cssText 会清掉内联 user-select 并触发无谓重排，拖选期间尤甚。
  function failApplyStyle() {
    if (!failPop) return;
    var sig = (pickDark() ? 'd' : 'l') + '|' + uiFontSize() + '|'
      + ((cfg && cfg.font_family) ? cfg.font_family : '');
    if (sig === failStyleStamp) return;
    failStyleStamp = sig;
    failPop.style.cssText = POP_BASE + popTheme() +
      (cfg && cfg.font_family ? 'font-family:' + cfg.font_family + ';' : '');
    failPop.style.maxWidth = '420px'; // 失败全文更宽；不在 cssText 里重复覆盖
    failPop.style.fontSize = uiFontSize() + 'px'; // cssText 重置后回写字号
    // POP_BASE 内联 user-select:none 会压过类里的 user-select:text：错误全文
    // 要可选中复制，cssText 重设后必须显式回写（含 -webkit- 前缀）。
    failPop.style.userSelect = 'text';
    failPop.style.webkitUserSelect = 'text';
  }

  // refreshFailPop 每 tick 跟随主题/字体重设面板样式并重画（数据 1s 节奏；
  // 内容未变时 renderFailPop 内部短路，不动 DOM）。
  function refreshFailPop() {
    if (!failPop || !failPop.parentNode) return;
    failApplyStyle();
    renderFailPop();
    positionFailPop();
  }

  function failPopOutside(ev) {
    if (failPop && !failPop.contains(ev.target) && !(bar && bar.contains(ev.target))) closeFailPop();
  }
  function failPopKey(ev) { if (ev.key === 'Escape') closeFailPop(); }

  function closeFailPop() {
    if (failPop && failPop.parentNode) failPop.parentNode.removeChild(failPop);
    failPop = null;
    failRows = null;
    failErr = false;
    failStamp = '';
    failSeq++; // 在途响应作废
    document.removeEventListener('click', failPopOutside, true);
    document.removeEventListener('keydown', failPopKey, true);
    window.removeEventListener('resize', closeFailPop);
  }

  function openFailPop() {
    if (!bar) return;
    if (pop) closePop(); // 主详情浮层让位（同一锚点只留一个浮层）
    failRows = null;
    failErr = false;
    failStamp = '';
    failStyleStamp = '';
    failPop = document.createElement('div');
    failPop.id = FAIL_POP_ID;
    failPop.className = 'zb-sb-fail-pop'; // 滚动/换行/可选中（样式单例注入）
    failApplyStyle(); // 字号跟随设置页 font_size（内部类 em 相对这根缩放）
    document.body.appendChild(failPop);
    failEnsureStyle();
    renderFailPop();
    positionFailPop();
    document.addEventListener('click', failPopOutside, true);
    document.addEventListener('keydown', failPopKey, true);
    window.addEventListener('resize', closeFailPop);
    if (curSid) fetchFailures(curSid);
  }

  // onFailClick 徽标点击：stopPropagation 不触发 bar 的详情浮层；再点收起。
  function onFailClick(ev) {
    if (ev) { ev.stopPropagation(); ev.preventDefault(); }
    if (failPop && failPop.parentNode) { closeFailPop(); return; }
    openFailPop();
  }

  // fetchFailures 拉失败列表（浮层打开期间每 tick 一次；序号只认最新响应，
  // 慢请求乱序到达不会覆盖新列表）。响应体契约=数组（服务端恒 [] 非 null）。
  function fetchFailures(sid) {
    if (disposed || !sid) return;
    var seq = ++failSeq;
    fetch(BASE + '/api/statusbar/failures?sid=' + encodeURIComponent(sid)).then(function (r) {
      if (!r.ok) throw new Error('HTTP ' + r.status);
      return r.json();
    }).then(function (list) {
      if (disposed || seq !== failSeq || !failPop || !failPop.parentNode) return;
      failRows = Array.isArray(list) ? list : [];
      failErr = false;
      refreshFailPop();
    }).catch(function () {
      if (disposed || seq !== failSeq || !failPop || !failPop.parentNode) return;
      failRows = null;
      failErr = true;
      refreshFailPop();
    });
  }

  // failTick 每 tick 门控（tick 内调用点）：仅浮层打开时才拉列表——关闭态
  // 零请求，避免常驻轮询；无合法 sid（draft）视为空列表，不回落全局查询。
  function failTick(sid) {
    if (!failPop || !failPop.parentNode) return;
    if (sid) { fetchFailures(sid); return; }
    failRows = [];
    failErr = false;
    refreshFailPop();
  }

  // ---------- 左侧栏 zb 按钮（T3 重做：运行时克隆参考按钮） ----------
  // 宿主「自动化」「插件市场」是通用 Button 组件（variant=ghost size=lg），
  // class 串由变体表＋tailwind-merge 合成——静态抄写必错（此前两轮侦察都
  // 认错了变体表），故运行时克隆参考按钮 className 再剔除激活态
  // bg-selected；主题色全走 CSS 变量，克隆后自动跟随亮暗。位置恒＝参考
  // 按钮之后：容器里其后还会渲染 0..N 个扩展按钮，appendChild 会把 zb 甩
  // 到扩展按钮之后，禁用。
  var SIDE_REF_SELS = ['[data-testid="plugin-store-sidebar-open"]',
    '[data-testid="automations-open"]'];
  var SIDE_REF_ATTRS = ['data-slot', 'data-variant', 'data-size'];
  var SIDE_LABEL = 'zb 后台';
  var SIDE_DOWN_LABEL = 'zb 未运行';
  var SIDE_OPEN_MIN_MS = 1500; // 去抖：每次 window.open 都会新开一个内置浏览器 tab
  var SIDE_FLASH_MS = 2000;    // 「zb 未运行」闪现时长
  var sideLastOpen = -SIDE_OPEN_MIN_MS; // 上次实际打开时刻（Date.now）
  // 自绘表盘图标：与宿主图标同规格（size-4＋stroke=currentColor 继承主题
  // 色），无内联 style——width/height 属性即语义类缺失时的兜底。
  var SIDE_ICON = '<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24"'
    + ' viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"'
    + ' stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"'
    + ' class="size-4">'
    + '<path d="M3.5 18a9.5 9.5 0 1 1 17 0"/>'
    + '<path d="M12 14l4-5"/>'
    + '<circle cx="12" cy="14" r="1.2" fill="currentColor" stroke="none"/></svg>';

  // findSideRef 按 SIDE_REF_SELS 优先级在容器内找直接子 BUTTON 参考按钮
  // （box.querySelector：宿主在别处渲染同名 testid——第二侧栏/弹层——时全局
  // 查询会被文档序在前的那个抢占；逐个选择器查而非逗号并查：选择器列表按
  // 文档序返回，会颠倒 SIDE_REF_SELS 的优先级）；都不满足＝null（宿主结构
  // 变了/远程控制态——调用方禁插）。
  function findSideRef(box) {
    if (!box) return null;
    for (var i = 0; i < SIDE_REF_SELS.length; i++) {
      var cand = box.querySelector(SIDE_REF_SELS[i]);
      if (cand && cand.parentNode === box && cand.tagName === 'BUTTON') return cand;
    }
    return null;
  }

  // openZb 点击入口：去抖（距上次打开不足 1500ms 的连点丢弃）→数据服务
  // 持续不可达（failCnt 达隐身阈）时不开窗、按钮文字闪「zb 未运行」→否则
  // 打开 zb Web UI。事件方法各自包 try（非标准事件对象也不炸）。
  function openZb(ev) {
    if (ev) {
      try { ev.preventDefault(); } catch (e) {}
      try { ev.stopPropagation(); } catch (e2) {}
    }
    // 覆盖层已开→再点即关。放在去抖与 failCnt 判定之前：去抖防的是每次
    // window.open 新开 tab，对关闭没有意义；服务中途挂掉时用户也得能关掉它。
    if (overlay) { closeOverlay(); return; }
    var now = Date.now();
    if (now - sideLastOpen < SIDE_OPEN_MIN_MS) return;
    if (failCnt >= FAIL_HIDE_AFTER) { flashSideDown(); return; }
    sideLastOpen = now;
    openInZCode(BASE);
  }

  // sideOpenMode 当前开窗方式：配置里的 side_open（服务端回显恒为合法值）；
  // 配置还没拉到（启动后首个 configTick 返回前）或取值不认识→缺省，与服务
  // 端 defaultStatusbarConfig 同值。2026-12-01 起缺省=external：内嵌各档都会
  // 把完整 zb UI（echarts 等）挂进 ZCode 宿主窗口、与其主线程竞争，实测特别
  // 卡；系统浏览器独立进程零宿主开销（内嵌各档仍可选）。
  var SIDE_OPEN_DEFAULT = 'external';
  function sideOpenMode() {
    var m = cfg && cfg.side_open;
    return (m === 'external' || m === 'embedded' || m === 'overlay' || m === 'fullscreen') ? m : SIDE_OPEN_DEFAULT;
  }

  // openInZCode 开窗（按 side_open 分四路，桥/开窗异常一律静默）：
  //   external（缺省）：window.zcode.openExternal（系统默认浏览器，独立进程）；
  //   overlay：切换 zb 自绘覆盖层（openOverlay；建不出来→落内置浏览器）；
  //   fullscreen：window.open 后让 ZCode 进入全幅（enterFullscreen；会话缩成
  //     右下角浮动卡片，观感上仍占着会话，故退居可选档）；
  //   embedded：window.open——主进程把 http(s) 转交渲染层，在右侧内置浏览器
  //     开 tab（应用内导航，与会话并排）。
  // window.open 抛错时 fullscreen/embedded 同落 external 兜底，且不启动全幅
  // 等待（没有新面板可全幅）。
  function openInZCode(url) {
    var zc = window.zcode;
    var ext = (zc && typeof zc.openExternal === 'function') ? zc : null;
    var mode = sideOpenMode();
    if (mode === 'external') {
      try { if (ext) ext.openExternal(url); } catch (e) { /* 桥异常静默 */ }
      return;
    }
    if (mode === 'overlay') {
      try { openOverlay(url); return; } catch (eOv) { /* 建覆盖层失败→落内置浏览器 */ }
    }
    try {
      window.open(url, '_blank');
      if (mode === 'fullscreen') enterFullscreen();
      return;
    } catch (e2) { /* 落兜底 */ }
    try { if (ext) ext.openExternal(url); } catch (e3) { /* 两级异常都静默 */ }
  }

  // ---------- 全幅（side_open=fullscreen）：window.open 后让 ZCode 进入全幅 ----------
  // ZCode 自带「侧栏页签全幅视图」：全幅时该面板铺满布局区（左侧栏保留），会话
  // 区缩成右下角浮动卡片（side-pane-full-view-floating-drawer，含输入框——不
  // 最小化会浮在 zb 页面上方遮挡内容，2026-11-26 真机截图反馈）。两种触发：
  // 点击 [data-testid="side-pane-full-view-toggle"]（带 aria-pressed/data-active，
  // 已全幅时再点会退出），或快捷键 Ctrl+Shift+F（macOS 为 Cmd+Shift+F；宿主绑定
  // CmdOrCtrl+Shift+f，监听 keydown）。切换按钮在 window.open 之后才渲染。浮动
  // 卡片头部自带最小化按钮（floating-minimize；最小化后缩成可拖拽圆泡
  // floating-bubble，点圆泡还原——zb 只做进入时的一次性收纳，此后用户手动展开
  // 不回点），以上均出自安装包代码静态分析（真机未验）。
  var FS_TOGGLE_SEL = '[data-testid="side-pane-full-view-toggle"]';
  var FS_MINIMIZE_SEL = '[data-testid="side-pane-full-view-floating-minimize"]';
  // 全幅宿主：data-side-pane-full-view-host＝normal|conversation|floating
  // （安装包静态分析实证；normal=未全幅，conversation=会话为前台，floating=
  // 侧栏内容铺满、会话是浮动卡片）。浮窗抽屉/圆泡用于宿主缺属性时退化判定。
  var FS_HOST_SEL = '[data-testid="side-pane-full-view-host"]';
  var FS_DRAWER_SEL = '[data-testid="side-pane-full-view-floating-drawer"]';
  var FS_BUBBLE_SEL = '[data-testid="side-pane-full-view-floating-bubble"]';
  var FS_WAIT_MS = 4000; // 等切换按钮+最小化按钮渲染的总时限；超时按阶段兜底
  var FS_POLL_MS = 100;  // 宿主没有 MutationObserver 时的轮询间隔
  var fsWatch = null;    // 进行中的全幅等待会话（同一时刻至多一个；dispose 统一清）

  function fsToggle() {
    try { return document.querySelector(FS_TOGGLE_SEL); } catch (e) { return null; }
  }

  function fsMinimizeBtn() {
    try { return document.querySelector(FS_MINIMIZE_SEL); } catch (e) { return null; }
  }

  // 全幅残影清理（2026-11-29 改运行时精确同步）：
  // ①最小化后的圆泡残影（floating-bubble）恒隐藏——它是常在元素（浮窗
  //   容器内），与会话无关，无条件规则即可；
  // ②主会话 composer 区（ANCHOR_SEL）压制**不得再用静态 :has()**：宿主在
  //   「切回已打开会话」时会让全幅切换按钮的 aria-pressed 残留在 DOM 上
  //   （缓存节点未复位），而全幅容器已不可见——静态 :has(...) 全局规则持续
  //   命中，composer 被永久 display:none（2026-11-29 用户真机现象：已打开
  //   过的会话切回后输入区消失，从未打开过的会话正常；真机待验修复）。
  //   改由 syncFsComposer 运行时判定「按钮按下 **且** 浮窗全幅真实存在」后
  //   写内联样式，不成立就无条件清除本实例设过的内联 display。
  // 圆泡样式按 id 幂等注入且不随 dispose 摘除：规则是无状态常量，对任何代
  // 实例恒正确，摘除只会在热更新空窗期让残影闪现。
  var FS_STYLE_ID = 'zb-fs-clean';
  function ensureFsClean() {
    try {
      if (document.getElementById(FS_STYLE_ID)) return;
      var st = document.createElement('style');
      st.id = FS_STYLE_ID;
      st.textContent = FS_BUBBLE_SEL + '{display:none!important}';
      (document.head || document.documentElement).appendChild(st);
    } catch (eStyle) { /* 静默：美观增强 */ }
  }

  // 已全幅判据：aria-pressed="true" 或 data-active="true"（安装包代码实证的两个
  // 状态属性）。只认明确的 true，其它形态一律按「未全幅」处理。
  function fsIsOn(btn) {
    return btn.getAttribute('aria-pressed') === 'true' || btn.getAttribute('data-active') === 'true';
  }

  // ---------- 全幅态与 composer 的运行时同步（2026-11-29） ----------
  // 判据来源＝安装包静态分析（styles-D2WmIVpU.js：全幅宿主
  // [data-testid="side-pane-full-view-host"] 自带 data-side-pane-full-view-host
  // ＝normal|conversation|floating；floating 态会话是浮动卡片、侧栏内容铺满
  // 布局区，conversation 态会话本身才是前台——后者不得压 composer）＋用户
  // 真机现象（切回已打开会话 composer 消失 / 新会话正常）。真机待验。
  // 反例警戒：禁按 [data-testid^="side-pane-full-view"] 泛匹配判可见——该
  // 前缀含 normal 态也恒渲染的全幅宿主与侧栏头部恒可见的切换按钮，泛匹配
  // 判据恒真，会把 composer 永久藏掉（与本次 bug 同型，2026-11-29 核验收窄）。
  var FS_COMPOSER_MS = 500;     // composer 同步周期（TICK_MS=1000 偏慢；dispose 必清）
  var FS_EXIT_WINDOW_MS = 2000; // 会话切换后等浮窗全幅出现并退出的一次性窗口
  var fsComposerTimer = 0;      // 500ms 同步回路定时器 id
  var fsComposerHidden = null;  // 本实例最近一次以 important 压制的 composer 元素
  var fsSidReady = false;       // 会话基线是否已建立（首轮只记基线，不算切换）
  var fsSidSeen = '';           // 上次观察到的 data-session-id
  var fsExitUntil = 0;          // >0＝会话切换后等待退全幅的窗口截止时刻

  // fsFloatingVisible 判「浮窗全幅」是否真实存在（expanded/minimized/collapsed
  // 三态都算）。宿主缺自报属性时退化：抽屉展开态（data-open=true）或圆泡存在
  // （最小化态圆泡被本脚本 display:none，只能用存在性判）。
  function fsFloatingVisible() {
    try {
      var host = document.querySelector(FS_HOST_SEL);
      if (host) {
        var mode = host.getAttribute('data-side-pane-full-view-host');
        if (mode === 'floating') return host.getClientRects().length > 0;
        if (mode === 'conversation' || mode === 'normal') return false;
      }
      var d = document.querySelector(FS_DRAWER_SEL);
      if (d && d.getAttribute('data-open') === 'true' && d.getClientRects().length > 0) return true;
      return !!document.querySelector(FS_BUBBLE_SEL);
    } catch (e) { return false; } // 判据异常按不可见：宁可少藏，不可多藏
  }

  // fsComposerNode 当前主会话 composer 区：限定会话 frame 内，避免误中侧栏
  // 其它会话页签的第二个 composer；frame 缺失时退化为文档首个。
  function fsComposerNode() {
    try {
      return document.querySelector('section[data-workspace-conversation-frame] ' + ANCHOR_SEL)
        || document.querySelector(ANCHOR_SEL);
    } catch (e) { return null; }
  }

  // fsClearComposer 只清除「本实例以 important 优先级设过」的 display：宿主
  // 自己也会给 composer 写内联 display:none（有请求在跑时，style 直接赋值），
  // 那种无 important 的形态不得误删（误删＝宿主本应隐藏时输入区闪现）。
  function fsClearComposer() {
    var el = fsComposerHidden;
    fsComposerHidden = null;
    if (!el) return;
    try {
      if (el.style.getPropertyValue('display') === 'none'
          && el.style.getPropertyPriority('display') === 'important') {
        el.style.removeProperty('display');
      }
    } catch (e) { /* 静默：美观增强 */ }
  }

  // syncFsComposer 运行时精确同步 composer 压制（替代原静态 :has() 两条规则）：
  //   判据 = 全幅切换按钮存在且 fsIsOn() **且** 浮窗全幅真实存在；
  //   成立→当前 composer 内联 display:none!important；
  //   不成立→无条件清除本实例设过的内联 display（切回已打开会话必须恢复）。
  // 新会话 DOM 重建后由判据自然放行（不会把新节点再次隐藏）。React 重渲染
  // 会整写 style 属性（可能冲掉内联 important），故按 FS_COMPOSER_MS 重贴。
  function syncFsComposer() {
    try {
      if (disposed) return;
      var btn = fsToggle();
      var on = !!(btn && fsIsOn(btn) && fsFloatingVisible());
      if (!on) { fsClearComposer(); return; }
      var el = fsComposerNode();
      if (!el) { fsClearComposer(); return; }
      if (fsComposerHidden !== el) fsClearComposer(); // 会话 DOM 换代：旧节点不再持有本实例样式
      el.style.setProperty('display', 'none', 'important');
      fsComposerHidden = el;
    } catch (e) { /* 静默：fail-open 绝不阻断会话区 */ }
  }

  // fsSyncTick 500ms 同步回路（task：tick 间隔 1000ms > 500ms 时允许独立定时器，
  // dispose 必清）：会话切换跟踪 + 退全幅 + composer 压制同拍执行。
  function fsSyncTick() {
    fsComposerTimer = 0;
    if (disposed) return;
    try { fsTrackSession(fsComposerNode()); } catch (eSid) { /* 静默 */ }
    try { fsExitFullViewForSession(); } catch (eExit) { /* 静默 */ }
    syncFsComposer();
    fsComposerTimer = setTimeout(fsSyncTick, FS_COMPOSER_MS);
  }

  // fsSyncEnsure 按当前开窗方式启停 500ms 回路（幂等）：回路里三件事（会话切换
  // 跟踪/退全幅/composer 压制）全是全幅态逻辑，side_open 非 fullscreen（2026-12-01
  // 起缺省 external）时每 500ms 的 DOM 查询纯属空转。配置每 CONFIG_MS 刷新，故
  // configTick 应用配置后与 start 各调一次；停回路必须连带清内联压制（fail-open：
  // 任何路径都不得让会话输入区保持隐藏）。
  function fsSyncEnsure() {
    if (!disposed && sideOpenMode() === 'fullscreen') {
      if (!fsComposerTimer) fsSyncTick();
      return;
    }
    if (fsComposerTimer) { clearTimeout(fsComposerTimer); fsComposerTimer = 0; }
    fsClearComposer();
  }

  // fsPaneSid 会话标识原值（含 "draft"）：readSid 会把 draft/缺失都归一为
  // null，无法区分「切到新会话」，这里要原值做变化检测。读不到返回 ''。
  function fsPaneSid(anchor) {
    try {
      var host = anchor && anchor.closest ? anchor.closest('[data-session-id]') : null;
      return (host && host.getAttribute('data-session-id')) || '';
    } catch (e) { return ''; }
  }

  // fsTrackSession 识别会话切换并开一次性退全幅窗口。宿主把全幅态按
  // 「workspace+owner(会话)」记忆（安装包静态分析：sidePaneFullViewByOwner，
  // 存取函数 JE/YE）：会话 A 全幅过，切回 A 时宿主恢复全幅——于是
  // 点侧栏「已打开过的会话」看起来切不过去（新会话无记忆故正常，用户真机
  // 现象；真机待验）。首轮只记基线；读不到 sid 不改基线（防抖动误判）。
  function fsTrackSession(anchor) {
    var sid = fsPaneSid(anchor);
    if (!sid) return;
    if (!fsSidReady) { fsSidReady = true; fsSidSeen = sid; return; }
    if (sid === fsSidSeen) return;
    fsSidSeen = sid;
    fsExitUntil = Date.now() + FS_EXIT_WINDOW_MS;
  }

  // fsExitFullViewForSession 在窗口内退出浮窗全幅：只在「按钮按下且浮窗全幅
  // 真实存在」时点一次宿主自己的切换按钮（与 enterFullscreen 进入同一按钮，
  // 不伪造会话项点击、不改宿主事件）。按钮未按下＝宿主已自行退出→清窗口；
  // 容器晚一两帧渲染→留在窗口内下轮再判；窗口超时清窗口。
  function fsExitFullViewForSession() {
    if (!fsExitUntil) return;
    if (Date.now() > fsExitUntil) { fsExitUntil = 0; return; }
    var btn = fsToggle();
    if (!btn || !fsIsOn(btn)) { fsExitUntil = 0; return; }
    if (!fsFloatingVisible()) return;
    fsExitUntil = 0;
    try { btn.click(); } catch (e) { /* 宿主按钮异常静默 */ }
  }

  // fsAttempt 推进一次全幅流程，返回新阶段：
  //   null        切换按钮未渲染（继续等）；
  //   'toggle'    已点切换按钮，全幅生效中（还需继续观察）；
  //   'on'        已全幅，但浮动卡片最小化按钮不可点（未渲染，或用户此前已
  //               手动最小化——目标态已达成）；
  //   'minimized' 已点最小化按钮，收纳完成（点击后按钮随卡片卸载，天然幂等）。
  function fsAttempt() {
    var btn = fsToggle();
    if (!btn || typeof btn.click !== 'function') return null;
    if (!fsIsOn(btn)) { try { btn.click(); } catch (eClick) { /* 宿主按钮点击异常静默 */ } return 'toggle'; }
    var min = fsMinimizeBtn();
    if (min && typeof min.click === 'function') { try { min.click(); } catch (eMin) { /* 静默 */ } return 'minimized'; }
    return 'on';
  }

  // fsStop 结束当前全幅等待会话（摘观察器、清轮询与限时定时器）。幂等。
  function fsStop() {
    var s = fsWatch;
    if (!s) return;
    fsWatch = null;
    if (s.observer) { try { s.observer.disconnect(); } catch (eDis) { /* 静默 */ } s.observer = null; }
    if (s.pollTimer) { clearTimeout(s.pollTimer); s.pollTimer = 0; }
    if (s.deadlineTimer) { clearTimeout(s.deadlineTimer); s.deadlineTimer = 0; }
  }

  // enterFullscreen 两阶段观察：未全幅→点切换按钮；已全幅→点浮动卡片最小化
  // 按钮。任一 tick 推进到 'minimized' 即收场。FS_WAIT_MS 内未进入全幅→兜底
  // 合成快捷键（与切换按钮同为「切换」语义，同一轮只许触发一次）；已进入全
  // 幅但最小化按钮始终没出现（宿主改版/用户此前已手动最小化）→超时静默收场
  // ——开窗已成功，卡片收纳只是美观增强，不重入快捷键。限时定时器先登记再
  // 做任何可能结束会话的事——fsStop 才清得掉它。
  function enterFullscreen() {
    fsStop(); // 去抖窗过后才可能再进这里；上一轮若还在先清，恒至多一轮
    if (disposed) return;
    var s = { observer: null, pollTimer: 0, deadlineTimer: 0, on: false };
    fsWatch = s;
    var live = function () { return fsWatch === s && !disposed; }; // 完成后/换代后入队的回调一律短路
    var finish = function () { if (fsWatch === s) fsStop(); };
    // fsStep 推进一步并记录「已全幅」供超时分支区分阶段；返回 true=收纳完成。
    var fsStep = function () {
      var r = fsAttempt();
      if (r === 'on') s.on = true;
      return r === 'minimized';
    };
    var deadline = function () {
      s.deadlineTimer = 0;
      if (!live()) return;
      var wasOn = s.on;
      fsStop();
      if (!wasOn && !fsAttempt()) sendFullscreenKey();
    };
    var poll = function () {
      s.pollTimer = 0;
      if (!live()) return;
      if (fsStep()) { finish(); return; }
      s.pollTimer = setTimeout(poll, FS_POLL_MS);
    };
    s.deadlineTimer = setTimeout(deadline, FS_WAIT_MS);
    if (fsStep()) { finish(); return; }
    var MO = window.MutationObserver;
    if (typeof MO === 'function') {
      try {
        s.observer = new MO(function () { if (live() && fsStep()) finish(); });
        s.observer.observe(document.documentElement, { childList: true, subtree: true });
      } catch (eObs) { s.observer = null; }
    }
    if (!s.observer) poll();
  }

  // sendFullscreenKey 合成全幅快捷键 keydown：Ctrl+Shift+F（macOS 为
  // Cmd+Shift+F，按 navigator.platform 含 "Mac" 判），派发到当前焦点元素（无
  // 焦点→body）。合成事件 isTrusted=false，宿主是否响应未验证——只在切换
  // 按钮没渲染出来时兜底。
  function sendFullscreenKey() {
    var platform = '';
    try { platform = (window.navigator && window.navigator.platform) || ''; } catch (eNav) { /* 静默 */ }
    var mac = /Mac/i.test(platform);
    try {
      var target = document.activeElement || document.body;
      target.dispatchEvent(new window.KeyboardEvent('keydown', {
        key: 'f', code: 'KeyF', ctrlKey: !mac, metaKey: mac, shiftKey: true,
        bubbles: true, cancelable: true
      }));
    } catch (eKey) { /* 构造器/派发异常静默：全幅只是增强，开窗已成功 */ }
  }

  // ---------- zb 覆盖层（side_open=overlay） ----------
  // zb 自绘覆盖层独占左侧栏以外的全部区域，再点侧栏按钮关闭。容器直挂 body：
  // 会话框架里带 transform 的祖先会劫持 fixed 的包含块（2026-11-25 胶囊贴在
  // composer 区而非视口底，同一根因）。left＝左侧栏右边界，随 resize 与每 tick
  // 同步；配色全走宿主 CSS 变量，跟随亮暗主题。iframe 不加 sandbox（会废掉
  // zb 页面自身的功能）。
  var OV_ID = 'zb-overlay';
  var OV_BAR_ID = 'zb-overlay-bar';
  var OV_FRAME_ID = 'zb-overlay-frame';
  var OV_Z = 2147483647; // 盖住宿主全部层：宿主层级体系未取证，取 int32 上限
  var OV_SIDE_SEL = '#sidebar[data-workspace-sidebar-panel]';
  var OV_FONT = '13px/1 ui-sans-serif,system-ui,sans-serif';
  // 点覆盖层之外的宿主区域＝用户要去别处：关闭覆盖层，那次点击照常交给
  // 宿主。不按选择器白名单猜宿主 DOM——2026-11-29 真机第二轮：会话行并不
  // 带 data-session-id（该标记只在会话 pane root 上），白名单点会话项无
  // 反应；改为「目标不在覆盖层内即关闭」，左侧栏任意入口/会话行/顶栏通吃。
  var overlay = null;    // 覆盖层容器（打开期间非 null）
  var ovFrame = null;    // 覆盖层内的 iframe
  var ovPressed = false; // 本实例给当前侧栏按钮置过 aria-pressed（关闭时据此还原）

  function ovButton(label, act, first) {
    var b = document.createElement('button');
    b.type = 'button';
    b.setAttribute('data-zb-act', act);
    b.textContent = label;
    b.style.cssText = 'flex:none;height:24px;padding:0 10px;border:1px solid var(--color-border);'
      + 'border-radius:6px;background:transparent;color:var(--color-foreground);font:' + OV_FONT
      + ';cursor:pointer' + (first ? ';margin-left:auto' : '');
    b.addEventListener('click', act === 'reload' ? reloadOverlay : closeOverlay);
    return b;
  }

  function ovFrameEl(url) {
    var f = document.createElement('iframe');
    f.id = OV_FRAME_ID;
    f.title = SIDE_LABEL;
    f.setAttribute('src', url);
    f.style.cssText = 'display:block;flex:1 1 auto;min-height:0;width:100%;border:0;'
      + 'background:var(--color-background)';
    return f;
  }

  // openOverlay 创建并挂载覆盖层：先离线建全再一次挂到 body（中途抛错不留
  // 半成品），挂载后才登记监听。覆盖层恒至多一层。
  function openOverlay(url) {
    var d = document;
    var root = d.body;
    if (!root) throw new Error('zb overlay: document.body 缺失');
    var bar = d.createElement('div');
    bar.id = OV_BAR_ID;
    bar.style.cssText = 'display:flex;align-items:center;gap:8px;flex:none;height:36px;padding:0 8px 0 12px;'
      + 'border-bottom:1px solid var(--color-border);background:var(--color-background);'
      + 'color:var(--color-foreground);font:' + OV_FONT;
    var title = d.createElement('span');
    title.textContent = SIDE_LABEL;
    title.style.cssText = 'flex:1 1 auto;overflow:hidden;text-overflow:ellipsis;white-space:nowrap';
    bar.appendChild(title);
    bar.appendChild(ovButton('刷新', 'reload', true));
    bar.appendChild(ovButton('关闭', 'close', false));
    var ov = d.createElement('div');
    ov.id = OV_ID;
    ov.setAttribute('role', 'dialog');
    ov.setAttribute('aria-label', SIDE_LABEL);
    ov.style.cssText = 'position:fixed;top:0;right:0;bottom:0;left:0;z-index:' + OV_Z + ';'
      + 'display:flex;flex-direction:column;background:var(--color-background);'
      + 'color:var(--color-foreground)';
    var frame = ovFrameEl(url);
    ov.appendChild(bar);
    ov.appendChild(frame);
    if (overlay) closeOverlay();
    overlay = ov;
    ovFrame = frame;
    syncOverlay();
    root.appendChild(ov);
    d.addEventListener('click', overlayOutside, true);
    d.addEventListener('keydown', overlayKey, true);
    window.addEventListener('resize', syncOverlay);
    syncSidePressed();
  }

  // closeOverlay 收起覆盖层并清干净监听；未打开时调用无害（dispose 无条件
  // 调）。按 id 摘除而不只认 overlay 变量：被宿主挪走的残留一并清掉。
  function closeOverlay() {
    overlay = null;
    ovFrame = null;
    try {
      document.removeEventListener('click', overlayOutside, true);
      document.removeEventListener('keydown', overlayKey, true);
      window.removeEventListener('resize', syncOverlay);
    } catch (eL) { /* 静默 */ }
    try {
      var list = document.querySelectorAll('#' + OV_ID);
      for (var i = 0; i < list.length; i++) {
        if (list[i].parentNode) list[i].parentNode.removeChild(list[i]);
      }
    } catch (eRm) { /* 静默 */ }
    syncSidePressed();
  }

  // overlayLeft 左侧栏右边界（覆盖层的 left）；找不到侧栏或量不出→0（铺满全宽）。
  function overlayLeft() {
    var el = null;
    try { el = document.querySelector(OV_SIDE_SEL); } catch (eQ) { el = null; }
    if (!el) return 0;
    var r = null;
    try { r = el.getBoundingClientRect(); } catch (eR) { r = null; }
    if (!r || !(r.right >= 0)) return 0;
    return Math.round(r.right);
  }

  function syncOverlay() {
    if (!overlay) return;
    try { overlay.style.left = overlayLeft() + 'px'; } catch (eS) { /* 静默 */ }
  }

  // syncSidePressed 覆盖层打开期间给侧栏「zb 后台」按钮置 aria-pressed="true"
  // （只改属性：className 是克隆宿主的，动不得）；关闭时还原，按钮被宿主
  // 重插后同步到新节点。
  function syncSidePressed() {
    if (!sideBtn) return;
    try {
      if (overlay) sideBtn.setAttribute('aria-pressed', 'true');
      else if (ovPressed) sideBtn.removeAttribute('aria-pressed');
      ovPressed = !!overlay;
    } catch (eP) { /* 静默 */ }
  }

  // reloadOverlay「刷新」：整只 iframe 换新（全新 browsing context 必重载；同值
  // 重赋 src 的效果依赖浏览器实现，不赌）。宿主页与 zb 不同源，访问不了
  // contentWindow.location。
  function reloadOverlay() {
    var ov = overlay;
    var old = ovFrame;
    if (!ov || !old) return;
    var fresh = ovFrameEl(BASE);
    ov.insertBefore(fresh, old);
    ov.removeChild(old);
    ovFrame = fresh;
  }

  // overlayOutside 捕获阶段的 document 点击：目标不在覆盖层内 → 关闭覆盖
  // 层（左侧栏会话行/任务/自动化/插件市场/顶栏…一律通吃），那次点击照常
  // 交给宿主。唯一豁免=覆盖层自身（工具条按钮自己处理）。只观察不拦截——
  // 不调 preventDefault/stopPropagation。
  function overlayOutside(ev) {
    if (!overlay) return;
    var t = ev && ev.target;
    var n = (t && t.nodeType === 1) ? t : (t ? t.parentNode : null);
    if (!n || n.nodeType !== 1) return;
    try {
      if (overlay.contains(n)) return;
    } catch (eC) { /* 宿主事件对象异常静默 */ }
    closeOverlay();
  }

  // overlayKey Esc 关闭覆盖层。焦点进了 iframe 后按键不冒泡到宿主文档，那时
  // 走工具条「关闭」或侧栏入口。
  function overlayKey(ev) {
    if (overlay && ev && (ev.key === 'Escape' || ev.key === 'Esc' || ev.keyCode === 27)) closeOverlay();
  }

  // flashSideDown 把按钮文本节点闪成「zb 未运行」，SIDE_FLASH_MS 后恢复；
  // 恢复时节点已不在文档中（宿主重渲染把按钮挪走）则不处理。闪现期间
  // 再点只顺延恢复时刻，不叠定时器。
  function flashSideDown() {
    var t = sideBtn ? sideBtn.firstChild : null;
    while (t && t.nodeType !== 3) t = t.nextSibling; // 文字是 button 的直接文本子节点
    if (!t) return;
    t.textContent = SIDE_DOWN_LABEL;
    if (flashTimer) { clearTimeout(flashTimer); flashTimer = 0; }
    flashTimer = setTimeout(function () {
      flashTimer = 0;
      if (t.isConnected) t.textContent = SIDE_LABEL;
    }, SIDE_FLASH_MS);
  }

  // ensureSideButton 挂/归位左侧栏按钮（每 tick 调用，调用方 try/catch 隔离）：
  //   - 容器缺失（折叠/首页/其他视图=常态）或参考按钮缺失→静默 return 禁插；
  //   - 已存在：被宿主重渲染挪位/挪出容器→insertBefore 归位到参考按钮之后
  //     （旧父非本容器时 insertBefore 自带摘除）；
  //   - 新建：克隆参考按钮 className（剔 bg-selected）与 data-slot/variant/
  //     size，内容＝内联 svg＋文本节点（与宿主同构：图标在前、文字是
  //     button 的直接文本子节点，不包 span）。
  function ensureSideButton() {
    // 宿主可能在文档序更前处另渲染同名容器（隐藏面板/弹层）：只看第一个
    // 容器时，按钮会挂进看不见的那个——遍历全部容器，取第一个 findSideRef
    // 命中的（顺序优先；单容器时与只查第一个等价）；全都不命中＝不插。
    var boxes = document.querySelectorAll(SIDE_SEL);
    var box = null;
    var ref = null;
    for (var i = 0; i < boxes.length; i++) {
      ref = findSideRef(boxes[i]);
      if (ref) { box = boxes[i]; break; }
    }
    if (!ref) return;
    var b = document.getElementById(SIDE_ID);
    if (b) {
      if (b.parentNode !== box || ref.nextSibling !== b) box.insertBefore(b, ref.nextSibling);
      sideBtn = b;
      syncSidePressed();
      return;
    }
    b = document.createElement('button');
    b.id = SIDE_ID;
    b.type = 'button';
    b.title = SIDE_LABEL;
    b.setAttribute('aria-label', SIDE_LABEL);
    b.className = ref.className;
    b.classList.remove('bg-selected');
    for (var i = 0; i < SIDE_REF_ATTRS.length; i++) {
      var v = ref.getAttribute(SIDE_REF_ATTRS[i]);
      if (v !== null && v !== '') b.setAttribute(SIDE_REF_ATTRS[i], v);
    }
    b.innerHTML = SIDE_ICON;
    b.appendChild(document.createTextNode(SIDE_LABEL));
    b.addEventListener('click', openZb);
    box.insertBefore(b, ref.nextSibling);
    sideBtn = b;
    syncSidePressed();
  }

  // ---------- 自热更新（T3.5 加固：显式 build id 巡检＋两阶段换代） ----------

  // BUILD_RE 从端点返回的脚本文首行取 build id（服务端＝sha256(脚本) 前 6
  // 字节 hex）。seenBuild＝已触发注入且未失败的版本：同一版本一轮巡检只注
  // 一次；注入失败即回退为 BUILD（injectFailed），下一轮把同一版本当新版本
  // 再注——失败必续接，节奏恒＝每 HOT_MS 一轮一次，不成风暴。
  var BUILD_RE = /__ZB_BUILD__="([0-9a-f]+)"/;
  var seenBuild = BUILD;

  function rmById(id) {
    try {
      var el = document.getElementById(id);
      if (el && el.parentNode) el.parentNode.removeChild(el);
    } catch (e) { /* dispose 链路禁炸 */ }
  }

  // dispose 本实例：清全部定时器 + document/window 级监听（closePop 内）+
  // 三类 DOM 与热更新 script 标签（按各自 id 删，含上一代残留）；全幅等待
  // 会话（fsStop：观察器＋限时/轮询定时器）与覆盖层（closeOverlay：DOM、
  // document/window 监听、侧栏按钮 aria-pressed）同在此清。pending
  // setTimeout 已清 + 各回调入口 disposed 短路双保险。禁 location.reload。
  // dispose 后实例可被 resume 复活（新实例启动失败的回滚路径）。
  function dispose() {
    disposed = true;
    if (tickTimer) { clearTimeout(tickTimer); tickTimer = 0; }
    if (cfgTimer) { clearTimeout(cfgTimer); cfgTimer = 0; }
    if (hotTimer) { clearInterval(hotTimer); hotTimer = 0; }
    if (retryTimer) { clearTimeout(retryTimer); retryTimer = 0; }
    if (flashTimer) { clearTimeout(flashTimer); flashTimer = 0; }
    if (fsComposerTimer) { clearTimeout(fsComposerTimer); fsComposerTimer = 0; }
    fsClearComposer(); // 热更新后残留内联 display 会永久藏住 composer
    fsExitUntil = 0;
    closePop();
    closeFailPop(); // 失败浮层（DOM/监听/在途响应序号）随实例清空
    fsStop();
    closeOverlay();
    rmById(BAR_ID);
    rmById(POP_ID);
    rmById(FAIL_POP_ID);
    rmById(SIDE_ID);
    rmById(OV_ID);
    rmById(HOT_SCRIPT_ID);
    rmById(STEER_STYLE_ID); // 灰显样式死节点：换代后新实例按需重注，回滚不残留
    rmById(FAIL_STYLE_ID);  // 失败浮层样式同上
    bar = null; pop = null; sideBtn = null;
    failPop = null; failRows = null; failErr = false; curSid = null;
    // 插话收尾状态随实例清空（换代/回滚复活后从零计次，不跨实例记忆；
    // 快照清空后，换代瞬间前后注入的气泡无基线＝不灰显不删，退回现状）。
    // 灰显标记一并摘除：属性与 class 分别查（宿主 re-render 可能只抹其一），
    // 回滚到不含本功能的旧脚本时不残留灰气泡。
    try {
      var marked = document.querySelectorAll('li[' + STEER_MARK_ATTR + ']');
      for (var iMark = 0; iMark < marked.length; iMark++) steerUnmark(marked[iMark]);
      marked = document.querySelectorAll('li.' + STEER_MARK_CLASS);
      for (var iClass = 0; iClass < marked.length; iClass++) steerUnmark(marked[iClass]);
    } catch (eMark) { /* dispose 链路禁炸 */ }
    steerDone = Object.create(null);
    steerTries = Object.create(null);
    steerHist = Object.create(null);
    steerPending = Object.create(null);
    steerLastDrain = null;
    steerLastDrainSid = null;
    steerLastTurn = null;
    steerLastTurnSid = null;
  }

  // resume 复活已被 dispose 的本实例（新实例启动失败时由其 boot 调用）：
  // DOM 已被 dispose 按 id 删净，挂载态/数据态必须整体归零重建——mode 也
  // 必须清：残留 'pill' 会让 ensureBar 在非回试 tick 直接返回而不建 bar，
  // render 随即对 null refs 解引用；mode 留旧值还会跳过 applyModeCss，
  // 配置（颜色/字体）不随重建生效。
  function resume() {
    disposed = false;
    bar = null; pop = null; sideBtn = null; refs = null;
    failPop = null; failRows = null; failErr = false; curSid = null;
    mode = ''; flowBad = 0;
    failCnt = 0;
    shown = false;
    fsSidReady = false; fsSidSeen = ''; // 会话基线重建：复活后首轮只记基线
    window.__ZB_EPOCH__ = self;
    start();
  }

  // 实例句柄：boot 两阶段靠它跨实例交接（dispose＝让位、resume＝回滚复活、
  // booted＝此前是否正常跑过——只有跑起来的旧实例才值得复活）。
  var self = { dispose: dispose, resume: resume, booted: false };
  window.__ZB_EPOCH__ = self;

  // injectNew 动态插 script 标签加载新版本（同 URL 新时间戳破缓存）；新版
  // 入口不杀本实例，由其 boot 在 start() 成功后才 dispose 本实例、失败则
  // resume 复活。插前已置 seenBuild（同一版本一轮巡检只注一次）；注入失败
  // ——异步 error 事件（serve 重启/网络抖动）或同步异常——一律走
  // injectFailed 续接，下一轮必再注入。
  // 不覆盖的形态：新版脚本能加载但语法错误。实测（Edge）语法错误不在
  // script 元素上触发 error（只走 window 的 error 事件，load 照常触发），
  // injectFailed 不会被调用——已启动的实例停在旧版本继续运行；叠加首启失败
  // 则重取链断。下发脚本是编译期嵌入的静态文件，语法错误靠部署前的
  // node --check／冒烟／渲染夹具拦，不在这里加 load 后接管检查（与两阶段
  // 让位语义有时序耦合，收益抵不过风险）。
  function injectNew() {
    var s = null;
    try {
      s = document.createElement('script');
      s.id = HOT_SCRIPT_ID;
      s.src = BASE + '/api/statusbar/js?t=' + Date.now();
      s.async = true;
      s.addEventListener('error', function () { injectFailed(s); });
      (document.head || document.documentElement).appendChild(s);
    } catch (e) { injectFailed(s); /* fail-open：按注入失败续接 */ }
  }

  // scheduleRetry「稍后重取」唯一入口：HOT_MS 后再 injectNew。调用方两处
  // ——boot（首启失败且无可复活旧实例）与 injectFailed（重取注入失败后续排）
  // ——共用 retryTimer，先清后排不叠加。调用时本实例已处于 disposed 态属
  // 正常（首启失败清掉了自身半成品），故不以其拦截。
  function scheduleRetry() {
    try {
      if (retryTimer) clearTimeout(retryTimer);
      retryTimer = setTimeout(injectNew, HOT_MS);
    } catch (eT) { /* fail-open */ }
  }

  // injectFailed 一次注入失败的续接——不变量：失败后下一轮巡检或重取定时器
  // 必然再发起注入。seenBuild 回退为 BUILD：已启动实例的下一轮巡检把同一
  // 版本重新当新版本；尚未启动成功（booted=false）的实例没有巡检在跑，改由
  // 重取定时器续上。已启动的旧实例不 dispose、不动 DOM/定时器，照常运行。
  // 失败标签顺手摘除（同 id 死标签逐轮累积，dispose 的 rmById 只删得掉首个）。
  function injectFailed(s) {
    seenBuild = BUILD;
    if (s) {
      try { if (s.parentNode) s.parentNode.removeChild(s); } catch (eRm) { /* 静默 */ }
    }
    if (!self.booted) scheduleRetry();
  }

  // hotCheck 每 60s 取端点脚本文比 build id：与自身相同、或已触发注入且未
  // 失败的版本→不动；不同→注入新版本。端点不可达/无 build 行→静默保持现状。
  // 「未失败」只指注入失败——script 取不到时 injectFailed 把 seenBuild 回退
  // 为 BUILD，下一轮同一版本当新版本再注。新版本加载成功但 boot 失败是另一
  // 回事，不走 injectFailed：注入方（旧实例）的 seenBuild 已停在启动失败的
  // 那个版本，新版起不来时它被 resume 复活，seenBuild 不回退——服务端不换
  // 版本，同一版本不会再试，直到服务端换版本或页面刷新。设计决定（非遗漏）：
  // 新版本若是确定性启动失败，每 60s 重试一次＝「dispose 旧实例→新实例起
  // 不来→resume 重建 DOM」的周期性闪断，不如停在旧版本；代价是瞬时性的启动
  // 失败同样不自愈，要靠服务端换版本（重部署）或刷新页面。
  function hotCheck() {
    if (disposed) return;
    fetch(BASE + '/api/statusbar/js?t=' + Date.now()).then(function (r) {
      if (!r.ok) throw new Error('HTTP ' + r.status);
      return r.text();
    }).then(function (txt) {
      if (disposed) return; // 取文途中换代：旧实例闭包禁再注入
      var m = BUILD_RE.exec(txt);
      if (!m || m[1] === BUILD || m[1] === seenBuild) return;
      seenBuild = m[1];
      injectNew();
    }).catch(function () { /* fail-open */ });
  }

  function hotStart() {
    hotTimer = setInterval(hotCheck, HOT_MS);
  }

  function tick() {
    if (disposed) return; // 换代后旧链回调短路（防双 tick 双 UI）
    tickN++;
    // 锚点每秒重试（注入早于页面渲染完成时）；bar 就绪后再发数据请求。
    var anchor = ensureBar();
    if (anchor) {
      // 会话 pane root 带 data-session-id（t??"draft"）：合法且非 draft 才带
      // ?sid= 精准会话；读不到/draft 无参，服务端自然回落焦点三档。sid 在
      // 本 tick 闭包里捕获并随响应透传给 render——响应在途切会话时不现读。
      var sid = readSid(anchor);
      fetch(BASE + '/api/statusbar/summary' + (sid ? '?sid=' + encodeURIComponent(sid) : '')).then(function (r) {
        if (!r.ok) throw new Error('HTTP ' + r.status);
        return r.json();
      }).then(function (j) {
        failCnt = 0;
        render(j, sid);
      }).catch(function () {
        failCnt++;
        if (failCnt >= FAIL_HIDE_AFTER) setVis(false); // 隐身不删，恢复即重现
      });
      // 失败浮层打开时每 tick 拉一次列表（仅打开时；门控在 failTick 内）。
      failTick(sid);
    }
    // 侧栏按钮每 tick 探测重插；独立 try/catch，异常禁波及胶囊主路径。
    try { ensureSideButton(); } catch (eSide) { /* 静默 */ }
    // 覆盖层左边界随侧栏宽度同步（侧栏折叠/展开不一定派发 window resize）
    if (overlay) { try { syncOverlay(); } catch (eOv) { /* 静默 */ } }
    tickTimer = setTimeout(tick, TICK_MS);
  }

  function configTick() {
    if (disposed) return; // 换代后旧链回调短路
    fetch(BASE + '/api/statusbar/config').then(function (r) {
      if (!r.ok) throw new Error('HTTP ' + r.status);
      return r.json();
    }).then(function (j) {
      if (j && j.config) { cfg = j.config; applyConfig(); fsSyncEnsure(); }
    }).catch(function () { /* 保持上一份配置，下一轮重试 */ });
    cfgTimer = setTimeout(configTick, CONFIG_MS);
  }

  function start() { tick(); configTick(); hotStart(); fsSyncEnsure(); }

  // boot 两阶段换代：先 dispose 旧实例再 start 新实例——新实例起不来时
  // dispose 掉自己的半成品，旧实例跑过（booted）就 resume 复活它（UI 不
  // 消失）；没有可复活的旧实例（首次加载即失败）才 60s 后重取脚本，服务
  // 端回滚后自愈。
  // 断链：boot 入口先把上一实例句柄转存进局部变量并置空。不置空＝每个实例
  // 闭包持有上一代，热更新多少次就留多少套实例作用域，任一旧实例被残留
  // 引用拖住（被宿主挪走仍被持有的 DOM 节点、在途请求回调），整条历史链都
  // 回收不了。boot 同步跑完，局部变量随栈帧释放；它只在入口调用一次，
  // resume/hotCheck/injectFailed/scheduleRetry 都不读上一实例句柄——本实例
  // 被复活后再次被接管，走的是新实例自己的 boot，与本实例无关。
  function boot() {
    retryTimer = 0;
    var old = prev;
    prev = null;
    var ok = false;
    try {
      if (old) { try { old.dispose(); } catch (ePrev) {} }
      ensureFsClean(); // 全幅残影清理（幂等常量，与实例生命周期无关）
      start();
      ok = true;
    } catch (eBoot) { ok = false; }
    if (ok) { self.booted = true; return; }
    try { dispose(); } catch (eSelf) {}
    if (old && old.booted) {           // 旧实例此前正常跑过：复活它
      try { old.resume(); return; } catch (eRes) {}
    }
    // 没有可复活的旧实例（首次加载即失败）：60s 后重取脚本，服务端回滚后自愈
    scheduleRetry();
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();
