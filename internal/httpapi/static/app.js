// app.js — zb Web UI v2 数据层与页面控制器（无框架原生 JS）。
// 分层契约（样式-数据解耦，改主题只动 theme.css）：
//   - api 层：唯一 fetch 出口；?mock=1 时切 window.ZB_MOCK（mock.js）。
//   - 格式化：fmtTokens 是 K/M/B 换算全站唯一入口（契约：<1000 原样；
//     K÷1e3 / M÷1e6 / B÷1e9；两位小数去尾零；缩写值由 tokensHTML 外层
//     span title 承载千分位完整值，原生悬停可查精确数）。
//   - 每页拆「数据→视图模型（纯函数）」与「视图模型→DOM（模板串）」两段。
//   - topbar（导航/健康点/消耗徽标）与全页星空层（skybox）为公共模块注入各页。
// 图表（T3 ECharts 迁移后）：容器显式定高（theme.css #trendchart/#chartbody），
// init 前必须 await ZB.animOK（IAB rAF 节流态降级 animation:false 首帧直落）；
// 按日堆叠柱分段正交不变量见 usageVM/dayOption（Σ段==当日输入）；按模型
// 三段堆叠同守正交：nonCache+cacheRead==Σ日矩阵 in、柱高=in+out（usageVM/modelOption）。
(function () {
'use strict';

const ZB = window.ZB = {};
const REDUCED = window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;

// ============================================================
// 1. mock 检测与 api 层（?mock=1 → 内嵌契约数据；未 mock 端点回落真 fetch）
// ============================================================
const MOCK = new URLSearchParams(location.search).get('mock') === '1' && !!window.ZB_MOCK;

// 写接口 token：各页服务端注入（var ZB_TOKEN，serve 侧统一 Replace 占位符
// __ZB_TOKEN__，2026-11-18 核对 review/usage/sessions/projects 均有注入）。
// 直接访问 /static/*.html 时占位符未替换、绑定可能
// 处于未初始化态，统一 try 包裹避免 app.js 整体崩溃。
function token() {
  try { return typeof ZB_TOKEN === 'string' ? ZB_TOKEN : ''; } catch (e) { return ''; }
}

function settle(r, text) {
  return text ? r.json().then(d => ({ ok: r.ok, code: r.status, data: d }))
              .catch(() => ({ ok: r.ok, code: r.status, data: {} }))
    : { ok: r.ok, code: r.status, data: {} };
}
ZB.api = {
  get(url) {
    if (MOCK) {
      const m = window.ZB_MOCK.serve('GET', url, null);
      if (m) return Promise.resolve(m);
    }
    // cache:'no-store' 双保险（服务端 /api/ 已统一 no-store 头）：防 webview
    // 层缓存旧 GET 响应导致 /kb 操作后列表不更新。
    return fetch(url, { cache: 'no-store' }).then(r => settle(r, true));
  },
  post(url, body) {
    if (MOCK) {
      const m = window.ZB_MOCK.serve('POST', url, body);
      if (m) return Promise.resolve(m);
    }
    return fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-ZB-Token': token() },
      body: body === null || body === undefined ? undefined : JSON.stringify(body)
    }).then(r => settle(r, true));
  }
};

// ============================================================
// 1.5 两段式确认（IAB 红线：原生 confirm 退役）
// ============================================================
// window.confirm 在 ZCode IAB 宿主不渲染原生对话框且挂起阻塞页面 JS
// （2026-11-18 白名单删除「点了没反应」根因，IAB 实测 click 阻塞+对话框
// 挂起）。arm 为同步返回形态的替代：首次调用置按钮待确认态（文案换
// confirmLabel+警示琥珀色，5min 超时自动复原）并返回 false；待确认态下
// 再次点击返回 true（先复原按钮防 fn 重渲染后残留态）。调用点形态：
//   if (!ZB.arm(btn, '确认?')) return;   // 替代 if (!window.confirm(...)) return;
// 零弹窗零 rAF，IAB 安全；armed 态存 dataset，容器重渲染自然丢弃。
// （2026-11-18 用户反馈超时 3s→5min：确认前往往要先核对内容，30s 为底线。）
ZB.arm = function (btn, confirmLabel) {
  if (!btn) return true;
  if (btn.dataset.armed === '1') {
    delete btn.dataset.armed;
    clearTimeout(+btn.dataset.armTimer || 0);
    btn.textContent = btn.dataset.armLabel;
    btn.style.color = '';
    return true;
  }
  btn.dataset.armed = '1';
  btn.dataset.armLabel = btn.textContent;
  btn.textContent = confirmLabel;
  btn.style.color = 'var(--amber, #fbbf24)';
  btn.dataset.armTimer = String(setTimeout(() => {
    delete btn.dataset.armed;
    btn.textContent = btn.dataset.armLabel;
    btn.style.color = '';
  }, 300000));
  return false;
};

// ============================================================
// 2. 格式化（数据层公共出口）
// ============================================================
ZB.fmt = {
  // K/M/B 契约（计划文件「API 契约 v2」）：1234→1.2K、195472740→195.5M。
  // v6 拆分出口：tokensParts 是 {数值,单位} 单一事实源，三个消费面各取所需
  // ——tokens 纯文本（行为不变）、tokensHTML 单位包 .nb-u（DOM/tooltip，
  // theme.css 小号弱色异字体）、tokensRich 供 ECharts canvas rich text
  // （canvas 内 CSS 类不生效，只能走 {n|..}{u|..} 标记+就地 rich 样式）。
  // 注意 tokens/HTML 出口不得依赖 this（countUp 以裸函数引用传入回调）。
  // 两位小数去尾零（"2.00"→"2"、"1.50"→"1.5"、"1.05"→"1.05"）；仅对含
  // 小数点的串去零，整数串原样（防 "10" 被吞成 "1"）。
  fx2(v) {
    const s = v.toFixed(2);
    return s.indexOf('.') < 0 ? s : s.replace(/0+$/, '').replace(/\.$/, '');
  },
  tokensParts(n) {
    n = Number(n) || 0;
    const neg = n < 0, v = Math.abs(n);
    if (v < 1000) return { num: String(n), unit: '' };
    const units = [[1e9, 'B'], [1e6, 'M'], [1e3, 'K']];
    for (const [div, suf] of units) {
      // 负数按绝对值换算（non_off_peak 快照缺口期可为负，全站缩写口径一致）
      if (v >= div) return { num: (neg ? '-' : '') + ZB.fmt.fx2(v / div), unit: suf };
    }
    return { num: String(n), unit: '' };
  },
  tokens(n) { const p = ZB.fmt.tokensParts(n); return p.num + p.unit; },
  // 自产安全标记：数字与单位均本函数拼装，无第三方字符串注入面。缩写换算
  // 有损（≥1000 才发生），此时外层 span title 承载 num() 千分位完整值——
  // 原生悬停可查精确数；未缩写值无损失不加层。
  tokensHTML(n) {
    n = Number(n) || 0;
    const p = ZB.fmt.tokensParts(n);
    const body = p.unit ? p.num + '<span class="nb-u">' + p.unit + '</span>' : String(n);
    return p.unit ? '<span title="' + ZB.fmt.num(n) + '">' + body + '</span>' : body;
  },
  tokensRich(n) {
    const p = ZB.fmt.tokensParts(n);
    return '{n|' + p.num + '}' + (p.unit ? '{u|' + p.unit + '}' : '');
  },
  // num：千分位显示出口（计数/耗时/轴刻度）。浮点必须限 ≤2 位小数——后端
  // p50/p90 等分位值浮点直传带 IEEE754 长尾（实测 53187.599999999984）；
  // 千分位只打整数段，防小数段被切成 1,234.5,678。尾零自然去除（0.30→0.3）。
  num(n) {
    n = Number(n) || 0;
    const fixed = String(Math.round(n * 100) / 100);
    const dot = fixed.indexOf('.');
    const ip = dot < 0 ? fixed : fixed.slice(0, dot);
    return ip.replace(/\B(?=(\d{3})+(?!\d))/g, ',') + (dot < 0 ? '' : fixed.slice(dot));
  },
  bytesParts(n) {
    n = Number(n) || 0;
    if (n < 1024) return { num: String(n), unit: 'B' };
    if (n < 1048576) return { num: ZB.fmt.fx2(n / 1024), unit: 'KB' };
    return { num: ZB.fmt.fx2(n / 1048576), unit: 'MB' };
  },
  // bytes：纯文本出口，当前无调用者，与 tokens() 同理作契约保留；DOM 场景用 bytesHTML
  bytes(n) { const p = ZB.fmt.bytesParts(n); return p.num + ' ' + p.unit; },
  bytesHTML(n) {
    const p = ZB.fmt.bytesParts(n);
    return p.num + ' <span class="nb-u">' + p.unit + '</span>';
  },
  pct(x) { return (Number(x) * 100 || 0).toFixed(1).replace(/\.0$/, '') + '%'; },
  // dur：耗时显示出口（M3 耗时明细，与 pct 同级纯文本）。契约：<1s 原样
  // ms；秒级 1 位小数去尾零（12.3s / 12s）；≥59.95s 起整秒四舍五入进位
  // （59.95s→1m00s，禁 0m60s）；分秒 2m05s；时分 1h23m。
  // 入参可为浮点分位值（后端 p50/p90 带 IEEE754 长尾），出口前先归一。
  dur(ms) {
    ms = Number(ms) || 0;
    if (ms < 1000) return Math.round(ms) + 'ms';
    const s = ms / 1000;
    if (s < 59.95) return String(Math.round(s * 10) / 10) + 's';
    const tot = Math.round(s); // 整秒归一后再进位，59.95~60s 边界不出 0m60s
    const m = Math.floor(tot / 60);
    if (m < 60) return m + 'm' + String(tot % 60).padStart(2, '0') + 's';
    return Math.floor(m / 60) + 'h' + String(m % 60).padStart(2, '0') + 'm';
  }
};

// ============================================================
// 2b. 显示层中文映射（数据值/字段名不改，仅展示出口套映射；未知值回退原样）
// ============================================================
// 错误分类（/api/sessions/{id}/anomalies errors[].category 值域）
const CATEGORY_ZH = {
  'not-read-yet': '未读就改',
  'modified-since-read': '读取后被改',
  'old-string-not-found': '查找串未命中',
  'off-peak-ticket': '错峰票证过期',
  'quota-limit': '配额超限',
  'network-tls': '网络异常',
  'agent-cancelled': '代理被取消',
  'bash-cancelled': '命令被取消',
  'input-schema': '参数校验失败',
  'other': '其他'
};
// 错误/任务状态（errors[].status 与 ops last_status 共用值域）
// M3 补 turn 级状态 cancelled（latency 轮次表用户中断/换向取消）。
const STATUS_ZH = {
  'recovered': '已恢复',
  'blocked': '受阻',
  'ok': '正常',
  'running': '运行中',
  'success': '成功',
  'completed': '已完成',
  'error': '失败',
  'cancelled': '已取消'
};
// 会话类别（agent_kind 数据值 main/subagent）
const AGENT_ZH = { 'main': '主会话', 'subagent': '子代理' };
// 围栏动作（guard-hits action 值域）：文案与 /review 围栏卡图例同源
// （ask=需确认/deny=已拦截/hint=恰时注入）；allow=白名单放行留痕（T2）；
// 未知值回退原样（枚举前向兼容契约）。
const GUARD_ACTION_ZH = {
  'ask': '需确认',
  'deny': '已拦截',
  'hint': '恰时注入',
  'allow': '放行'
};
// 异常类型（anomalies[].type 值域）：analyze 现行常量 4 种 + 旧快照历史别名
// （usage top_sessions 读 session_cache/daily_report，重跑 analyze 前仍是旧串）
// + 前向兼容形态（tool_error 早期单数 / phantom 系）；未知值回退原样。
const ANOMALY_ZH = {
  'ctx_over_discipline': '上下文超限',
  'ctx_near_hardlimit': '接近模型上限',
  'high_retry': '重试过多',
  'tool_errors': '工具错误',
  'tool_error': '工具错误',
  'phantom': '疑似重复计费',
  'phantom_pure': '疑似重复计费',
  'phantom_partial': '疑似重复计费',
  'main_over_300k': '上下文超限',
  'subagent_over_200k': '子代理超限',
  'near_hard_limit': '接近模型上限'
};
ZB.zh = {
  category: c => CATEGORY_ZH[c] || c,
  status: s => STATUS_ZH[s] || s,
  agent: k => AGENT_ZH[k] || k,
  anomaly: t => ANOMALY_ZH[t] || t,
  guardAction: a => GUARD_ACTION_ZH[a] || a
};

// ============================================================
// 3. 转义与命中高亮（先 esc 再包 <mark>：不引入新注入面）
// ============================================================
ZB.esc = function (s) {
  return String(s).replace(/[&<>"']/g, c => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
};
function escReg(s) { return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'); }
ZB.mark = function (escapedText, q) {
  if (!q) return escapedText;
  try {
    return escapedText.replace(new RegExp(escReg(ZB.esc(q)), 'gi'), '<mark>$&</mark>');
  } catch (e) { return escapedText; }
};

// Markdown 渲染（/kb 正文）：输入先 PUA 哨兵编码（< & " → U+E000..E002）
// 再 marked.parse，输出统一还原为 HTML 实体。Why 不用实体前置转义：marked
// 对 code 路径做无前瞻二次转义，实体输入会显示成 &amp;quot; 字面（双重
// 转义缺陷，vision 深水区实证）；哨兵让 marked 全路径（code/段落/表格/
// alt）视作普通文本零转义。安全：还原产物全是实体形态——浏览器先定界
// 标签/属性再解码实体，&quot; 不截断属性、&lt; 不开标签，用户输入绝不
// 产生裸 <（knowledge submit 通道外部内容可入库，此防线不可省）；> 不
// 编码=保 GFM blockquote 语法可渲染。
function mdEnc(s) {
  return String(s).replace(/[<&"]/g, c => ({ '<': '\uE000', '&': '\uE001', '"': '\uE002' }[c]));
}
function mdRestore(html) {
  return String(html).replace(/[\uE000\uE001\uE002]/g, c => (
    { '\uE000': '&lt;', '\uE001': '&amp;', '\uE002': '&quot;' }[c]));
}
ZB.md = function (text) {
  const s = String(text || '');
  const mk = window.marked;
  if (mk && typeof mk.parse === 'function') {
    if (!ZB._mdInit) { // 一次性关 headerIds/mangle：防生成 id 泄入全局 DOM
      try {
        mk.setOptions({ headerIds: false, mangle: false });
        // marked 4 默认不滤链接协议（sanitize 已弃用缺省关）——自挂 link
        // 渲染器，按其 sanitize 时代 denylist（javascript/vbscript/file/
        // data:）把危险 href 降级纯文本，堵 /kb 无 CSP 页的点击执行向量。
        // href/title 源自哨兵编码后的输入（无原始 "），还原后为实体形态，
        // 不存在属性越界。
        mk.use({
          renderer: {
            link(href, title, text) {
              if (/^\s*(javascript|vbscript|file|data):/i.test(String(href || ''))) return text;
              return '<a href="' + href + '"' + (title ? ' title="' + title + '"' : '') + '>' + text + '</a>';
            },
            // image 同款 denylist（P1 补口：javascript:/data:image/svg+xml 作
            // src 虽在 img 语境多数浏览器不执行，按 link 同一 denylist 一致
            // 封死并降级 alt 文本——防御纵深）；alt 同上无越界
            image(href, title, text) {
              if (/^\s*(javascript|vbscript|file|data):/i.test(String(href || ''))) return text;
              return '<img src="' + href + '" alt="' + text + '"' + (title ? ' title="' + title + '"' : '') + '>';
            }
          }
        });
        // 置位必须在 use 挂钩成功之后：init 抛异常不置位，下次调用重试
        // 重挂 denylist，防线不只剩哨兵编码一道
        ZB._mdInit = true;
      } catch (e) {
        console.warn('zb md fallback:', e && e.message); // 降级可观测（对照 serve F4 观测日志先例）
      }
    }
    try { return mdRestore(mk.parse(mdEnc(s))); } catch (e) {
      console.warn('zb md fallback:', e && e.message); /* 落入下方回退 */
    }
  }
  // 回退=纯文本展示：哨兵不适用（无 marked 消费），ZB.esc 全量转义原始
  // 字符后按换行转 <br>，显示原字符字面
  return ZB.esc(s).replace(/\n/g, '<br>');
};

// 渲染后命中高亮（md 化配套）：md 正文禁用 ZB.mark 预注入（mark 标签会被
// escape 破坏 md 结构），改为对渲染结果 DOM 的文本节点拆分包 <mark>；
// 大小写不敏感与 ZB.mark 对齐（indexOf 平面匹配，无正则元字符风险）。
ZB.markText = function (rootEl, q) {
  if (!rootEl || !q) return;
  const needle = String(q).toLowerCase();
  if (!needle) return;
  const walker = document.createTreeWalker(rootEl, NodeFilter.SHOW_TEXT, {
    acceptNode: n => {
      if (!n.nodeValue || n.nodeValue.toLowerCase().indexOf(needle) < 0) return NodeFilter.FILTER_REJECT;
      // 跳过 SCRIPT/STYLE 与已高亮节点的后代（含 ZB.mark 产物，防双重包裹）
      for (let p = n.parentNode; p && p !== rootEl; p = p.parentNode) {
        const t = p.nodeName;
        if (t === 'SCRIPT' || t === 'STYLE' || t === 'MARK') return NodeFilter.FILTER_REJECT;
      }
      return NodeFilter.FILTER_ACCEPT;
    }
  });
  const hits = [];
  for (let n = walker.nextNode(); n; n = walker.nextNode()) hits.push(n);
  hits.forEach(n => {
    const frag = document.createDocumentFragment();
    let rest = n.nodeValue;
    let idx;
    while ((idx = rest.toLowerCase().indexOf(needle)) >= 0) {
      if (idx > 0) frag.appendChild(document.createTextNode(rest.slice(0, idx)));
      const m = document.createElement('mark');
      m.textContent = rest.slice(idx, idx + needle.length);
      frag.appendChild(m);
      rest = rest.slice(idx + needle.length);
    }
    if (rest) frag.appendChild(document.createTextNode(rest));
    n.parentNode.replaceChild(frag, n);
  });
};

// ============================================================
// 4. 全页星空夜空（v4.4：替换 topbar canvas 粒子——纯 CSS transform/opacity
//    合成器动画，不依赖 rAF：IAB 节流态仅装饰停摆不破坏功能；星点/流星/
//    彗星样式与动画全在 theme.css，reduced-motion 由 CSS 媒体查询停用）
// ============================================================
function mountSkybox() {
  const sky = document.createElement('div');
  sky.className = 'skybox';
  sky.setAttribute('aria-hidden', 'true');
  sky.innerHTML =
    '<i class="stars-a"></i><i class="stars-b"></i>' +
    '<i class="meteor m1"></i><i class="meteor m2"></i><i class="meteor m3"></i>' +
    '<i class="comet"></i>';
  // body 直下首个子元素：z-index:-1 的 fixed 层沉在 body 背景之上、
  // 非定位内容（.container）之下，pointer-events:none 不遮交互。
  document.body.insertBefore(sky, document.body.firstChild);
}

// ============================================================
// 5. topbar 公共模块：大气标头（渐变横幅+导航+消耗徽标+健康点）
// ============================================================
ZB.mountTopbar = function (active) {
  const NAV = [
    ['kb', '/', '知识库'],
    ['usage', '/usage', '用量'],
    ['sessions', '/sessions', '会话'],
    ['review', '/review', '统计'],
    ['projects', '/projects', '台账'],
    ['statusbar', '/statusbar', '状态条']
  ];
  const links = NAV.map(([key, href, label]) =>
    '<a href="' + href + '"' + (key === active ? ' class="active"' : '') + '>' + label + '</a>').join('');
  const header = document.createElement('header');
  header.className = 'topbar';
  header.innerHTML =
    '<div class="topbar-inner">' +
    '<a class="brand" href="/">zb<small>ZB · 知识中枢</small></a>' +
    '<nav class="nav">' + links + '</nav>' +
    '<span class="badges">' +
    '<span class="badge loading" id="badge-total" title="全时段全库总消耗（输入+输出）">总消耗 <b>—</b></span>' +
    '<span class="badge badge-ops loading" id="badge-ops" title="运维整理任务累计消耗">运维 <b>—</b></span>' +
    '</span>' +
    '<span class="nav-right">' +
    '<button type="button" class="gearbtn" id="btn-settings" title="设置" aria-label="设置">' +
    '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="3"></circle><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z"></path></svg>' +
    '</button>' +
    '<button type="button" class="gearbtn" id="theme-btn" title="界面主题" aria-label="切换界面主题">' +
    '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="9"></circle><path d="M12 3a9 9 0 0 1 0 18z" fill="currentColor" stroke="none"></path></svg>' +
    '</button>' +
    '<span class="seg" id="zoombtns" role="group" aria-label="界面缩放">' +
    '<button type="button" data-zoom="sm">小</button>' +
    '<button type="button" data-zoom="md">中</button>' +
    '<button type="button" data-zoom="lg">大</button>' +
    '</span>' +
    '<span class="dot" id="health-dot"></span><span id="health-txt">连接中…</span></span>' +
    '</div><i class="topbar-glow"></i>';
  mountSkybox(); // 星空须为 body 首子（topbar 插其后再排 container）
  document.body.insertBefore(header, document.body.firstChild);

  // —— 界面缩放三档（sm 缩小 / md 缺省 / lg 放大；T3 起为根字号方案——
  //    html[data-zoom] 控根字号 14/16/19px，theme.css 末尾；弃 body zoom
  //    根除 Chromium 坐标漂移）。localStorage('zb-zoom') 持久化（键与取值
  //    不变，用户无感迁移），非法值归 md；读写 try 包裹（隐私模式/file://
  //    下 localStorage 可能抛异常）。 ——
  const zoomSeg = header.querySelector('#zoombtns');
  function applyZoom(z) {
    const cur = (z === 'sm' || z === 'lg') ? z : 'md';
    document.documentElement.dataset.zoom = cur;
    try { localStorage.setItem('zb-zoom', cur); } catch (e) { /* 持久化失败不影响当次会话 */ }
    zoomSeg.querySelectorAll('button').forEach(b => b.classList.toggle('active', b.getAttribute('data-zoom') === cur));
    ZB.rerenderCharts(); // T3：根字号档位变化，canvas 字号须按新 zoomFactor 重算重渲
    // v16：setOption 不重读容器尺寸——rem 切档后容器已变而画布位图仍是
    // 旧档宽度（大→中/小档画布向右溢出卡片）。dispatch 一枚 resize 复用
    // 全站五处 window-resize→chart.resize() 监听链（usage/sessions/review
    // 全覆盖，未来图表挂 window resize 即自动跟随）；display:none 下的图
    // 表 resize 至 0 无害，恢复可见时既有 resize 链自愈（g2 切换同款防御）。
    window.dispatchEvent(new Event('resize'));
  }
  zoomSeg.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-zoom]');
    if (btn) applyZoom(btn.getAttribute('data-zoom'));
  });
  let savedZoom = '';
  try { savedZoom = localStorage.getItem('zb-zoom') || ''; } catch (e) { /* 读失败走缺省 md */ }
  applyZoom(savedZoom);

  // 设置齿轮（2026-11-29）：topbar 全站入口改为跳转设置中心 /settings
  // （单页七区收拢；原「定时任务设置」浮窗已迁 settings.js，见该文件头注释）。
  header.querySelector('#btn-settings').addEventListener('click', () => { location.href = '/settings'; });

  // 主题按钮（T1a）：topbar 常驻入口 → 主题切换浮窗（见 ZB.openThemePicker）。
  header.querySelector('#theme-btn').addEventListener('click', () => ZB.openThemePicker());

  ZB.api.get('/api/health').then(r => {
    const dot = document.getElementById('health-dot');
    const txt = document.getElementById('health-txt');
    if (r.ok && r.data.ok) { dot.className = 'dot ok'; txt.textContent = 'v' + (r.data.version || '?'); }
    else { dot.className = 'dot bad'; txt.textContent = '错误 ' + r.code; }
  }).catch(() => {
    document.getElementById('health-dot').className = 'dot bad';
    document.getElementById('health-txt').textContent = '离线';
  });

  // 消耗徽标（/api/ops/summary，T4 接真数据；失败优雅降级为 —）。
  // 口径（领域致命项 1）：input 已含 cache_read，总消耗 = in+out+reasoning。
  ZB.api.get('/api/ops/summary').then(r => {
    if (!r.ok) return;
    const t = r.data.total || {};
    // 推理 token 实证恒 0（v3 列删除决策），合计口径收敛为输入+输出
    const total = (t.in || 0) + (t.out || 0);
    const elT = document.getElementById('badge-total');
    elT.classList.remove('loading');
    elT.querySelector('b').innerHTML = ZB.fmt.tokensHTML(total);
    const ops = (r.data.ops && r.data.ops.cumulative && r.data.ops.cumulative.total) || 0;
    const elO = document.getElementById('badge-ops');
    elO.classList.remove('loading');
    elO.querySelector('b').innerHTML = ZB.fmt.tokensHTML(ops);
  }).catch(() => { /* 徽标保持 — */ });
};

// ============================================================
// 5b. 返回顶部（四页公共：右下悬浮圆钮，scrollY>600 渐显，点击平滑回顶）
// ============================================================
// scrollTo smooth 兜底：部分内嵌 webview 忽略 smooth 选项导致整体不动
// （实证 IAB guest），80ms 内无位移则降级瞬时跳转。
function scrollToY(top) {
  const y0 = window.scrollY;
  window.scrollTo({ top, behavior: REDUCED ? 'auto' : 'smooth' });
  if (!REDUCED && y0 !== top) {
    setTimeout(() => { if (window.scrollY === y0) window.scrollTo(0, top); }, 80);
  }
}

ZB.mountBackTop = function () {
  const btn = document.createElement('button');
  btn.className = 'backtop';
  btn.type = 'button';
  btn.title = '返回顶部';
  btn.setAttribute('aria-label', '返回顶部');
  btn.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" ' +
    'stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5"/><polyline points="5 12 12 5 19 12"/></svg>';
  // 渐显阈值 600px：首屏内不打扰，长列表滚动过深才出现
  const onScroll = () => btn.classList.toggle('show', window.scrollY > 600);
  window.addEventListener('scroll', onScroll, { passive: true });
  btn.addEventListener('click', () => {
    scrollToY(0);
  });
  document.body.appendChild(btn);
  onScroll(); // 深锚点直达时首帧即判定
};

// ============================================================
// 5c. 图表基建（ECharts 公共层：动画探测 + 深色 HUD 公共 option）
// ============================================================
// 动画能力探测（仿 scrollToY 80ms 兜底）：IAB webview 节流态 rAF 不触发
// （countUp 同根因，实测 visibility=visible 下 1180ms 不执行），echarts
// 入场/过渡动画同样依赖 rAF 推进帧——数据可见性禁依赖动画帧，探测失败
// 全局 animation:false 让 setOption 首帧直落终值。Promise 单例 + 结果缓存
// （ZB.chartOpts 同步读取；null=未决按 false 处理）；所有图表 init 前
// await（首屏 +80ms 无感），禁止未 await 就 init。
let chartAnimOK = null; // null=未决（chartOpts 视同 false：可见性优先）
ZB.animOK = new Promise(resolve => {
  if (REDUCED || typeof requestAnimationFrame !== 'function') {
    chartAnimOK = false;
    resolve(false);
    return;
  }
  let done = false;
  const finish = v => { if (!done) { done = true; chartAnimOK = v; resolve(v); } };
  requestAnimationFrame(() => finish(true));
  setTimeout(() => finish(false), 80); // 超时兜底：rAF 一直不触发（IAB 节流态）
});

// 深色 HUD 公共 option：动画开关/字体/网格 rgba/tooltip 玻璃底由这里统一
// 注入，各图只补自己的 series/坐标轴（浅合并覆盖）。tooltip 键值行复用
// .tip-date/.kv 契约类（theme.css .echarts-tip 叠加行距；数值 mono 由
// .kv .v 契约负责）——echarts tooltip DOM 挂在图表容器内，页面样式可作用。
ZB.chartOpts = function () {
  return {
    // 未决/false 一律关动画（IAB 致命项：动画停在首帧 = 终值不可见）
    animation: chartAnimOK === true,
    textStyle: {
      // v5 二轮提亮教训保留（深底刻度低对比不可读）；T1b 起全图文字基色
      // =theme.css --chart-ink 令牌经 PALETTE 运行时读取（各 option 的
      // axisLabel/legend/nameTextStyle 与此同源，色值单一事实源在 CSS）。
      color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12.5),
      fontFamily: 'system-ui, -apple-system, "Segoe UI", Roboto, "Microsoft YaHei", sans-serif'
    },
    // v5 遮挡审计：containLabel 把轴标签计入 grid 布局（left/right 退化为
    // 标签外补白），彻底防 y 轴刻度/x 轴日期被 canvas 边缘裁切——原 52/56
    // 手工预留按最长标签估宽，缩放档位/长数值下有裁字风险。day/model/
    // trend/perf 四图共用本 grid（dirs/errchart 有自己的 grid）。
    grid: { left: 12, right: 16, top: 36, bottom: 6, containLabel: true },
    tooltip: {
      className: 'echarts-tip',
      backgroundColor: ZB.rgba('glass', .92),
      borderColor: ZB.rgba('edge', .35),
      borderWidth: 1,
      padding: [10, 14],
      // v15 条8：字号升一档（12.5→14）+enterable 允许移入选中复制（CSS
      // .echarts-tip user-select:text 配套）；hideDelay 加大防移入途中被
      // 收起（enterable 与 hover 抖动的配套项，IAB 下行为降级可接受）。
      enterable: true,
      hideDelay: 350,
      textStyle: { color: ZB.PALETTE.inkHi, fontSize: ZB.fsz(14) },
      // 纯黑主投影是全主题通用的中性色（CSS --shadow 各主题同用纯黑），
      // 本文件唯一保留的字面量；青色辉光走 --cyan-rgb 令牌随主题变。
      extraCssText: 'backdrop-filter: blur(12px); -webkit-backdrop-filter: blur(12px);' +
        ' border-radius: 10px; box-shadow: 0 8px 32px rgba(0, 0, 0, .5), 0 0 18px ' + ZB.rgba('cyan', .12) + ';'
    }
  };
};

// ============ 图表色板 PALETTE（T1b 主题联动：消灭手抄镜像） ============
// 契约：canvas/echarts 一切颜色禁字面量——色值单一事实源=theme.css 令牌，
// 经 getComputedStyle(document.documentElement) 运行时读取缓存于
// ZB.PALETTE（canvas 读不到 CSS var，这是唯一桥）；切主题（ZB.applyTheme）
// 后 refreshPalette 重读 + rerenderCharts 重渲全部已挂图表（注册表
// _paletteRerenders 收纳各页既有 setOption 重渲入口，无第二套实例管理）。
// 改主题色只动 theme.css，app.js 零手工同步（原 MODEL_COLORS/TOKEN_RICH
// 双处手抄契约废止）。--x-rgb 三元组令牌由 ZB.rgba(名, α) 拼 rgba 半透明
// 族；实色 rgb() 键直接以 PALETTE.err/rate/heal/p90 等暴露。
ZB.PALETTE = null;
ZB.refreshPalette = function () {
  const cs = getComputedStyle(document.documentElement);
  const v = name => (cs.getPropertyValue(name) || '').trim();
  const rgbs = name => 'rgb(' + v(name) + ')';
  const chart = [];
  for (let i = 1; i <= 6; i++) chart.push(v('--chart-' + i));
  ZB.PALETTE = {
    chart,                              // 序列色 --chart-1..6（原 MODEL_COLORS）
    other: rgbs('--slate-deep-rgb'),    // 第 7+ 模型/「其他」段（原手抄 #64748b）
    cyan: v('--cyan'),                  // TOKEN_RICH 单位色/错误图选中柱
    chartInk: v('--chart-ink'),         // 图表正文/刻度/图例（原手抄 #c3d3ee）
    inkHi: v('--ink-hi'),               // tooltip 正文（原手抄 #e8f0ff）
    ink2: v('--ink-2'),                 // 次级图表文字/事件标签（原手抄 #a3b0cc）
    inkDim: v('--ink-dim'),             // 弱化文字/事件虚线（原手抄 #8b95b0）
    roseHi: v('--rose-hi'),             // 健康线标注字（原手抄 #ffb3c1）
    err: rgbs('--err-rgb'),             // 错误红（--err-rgb 语义令牌）
    rate: rgbs('--rate-rgb'),           // 占比黄
    heal: rgbs('--heal-rgb'),           // 自愈蓝
    p90: rgbs('--p90-rgb'),             // P90 深档青
    indigoDeep: rgbs('--indigo-deep-rgb'),
    rgb: {                              // 三元组缓存（ZB.rgba 拼 alpha 族）
      chart1: v('--chart-1-rgb'), chart4: v('--chart-4-rgb'),
      cyan: v('--cyan-rgb'), edge: v('--edge-rgb'),
      slate: v('--slate-rgb'), slateDeep: v('--slate-deep-rgb'),
      glass: v('--glass-rgb'), glassDeep: v('--glass-deep-rgb'),
      err: v('--err-rgb'), rate: v('--rate-rgb'), heal: v('--heal-rgb'),
      p90: v('--p90-rgb'), indigoDeep: v('--indigo-deep-rgb')
    }
  };
};
// rgba 半透明族拼装：key=PALETTE.rgb 名（ZB.rgba('edge', .25)=轴线族）
ZB.rgba = function (key, a) {
  const t = ZB.PALETTE && ZB.PALETTE.rgb[key];
  return t ? 'rgba(' + t + ', ' + a + ')' : '';
};
// 图表重渲注册表：各页图表持卡方自注册既有重渲入口（闭包内守卫 no-op），
// applyTheme 切档后统一回调；单图异常不阻断其余（try 包裹）。
ZB._paletteRerenders = [];
ZB.rerenderCharts = function () {
  ZB._paletteRerenders.forEach(fn => { try { fn(); } catch (e) { /* 单图失败不阻断其余 */ } });
};

// 根字号缩放系数（T3 rem 方案）：body zoom 废除（Chromium 坐标记账错位族
// 系→切档指针漂移），档位=html font-size（sm 14/md 16/lg 19px），CSS rem
// 族随之缩放；echarts canvas 是位图不跟 CSS 缩放，option 构建时字号须乘
// 本系数对齐档位（间距/网格/容器尺寸不乘——布局稳定零连锁）。计算失败
// 回退 1（=md 档语义，getComputedStyle 在怪异环境下可能抛/返回空）。
ZB.zoomFactor = function () {
  try {
    const fs = parseFloat(getComputedStyle(document.documentElement).fontSize);
    return fs > 0 ? fs / 16 : 1;
  } catch (e) { return 1; }
};
// 图表字号缩放入口：n=md 档基准字号（设计稿 px 值），运行时乘档位系数；
// 各 option 的 fontSize/配套 lineHeight 一律经此，禁止裸 px 字号。
ZB.fsz = function (n) { return n * ZB.zoomFactor(); };

// 重大调整节点（2026-10-18 数据化）：清单源=GET /api/trend/events（zb 数据
// 根 milestones.json，缺失/坏文件回退服务端内置表），/review 页 init 时
// fetch 一次存此变量；fetch 失败维持空清单静默（端点恒 200，失败面仅本地
// 网络异常）。渲染时按当前窗口日期集过滤：日期不在窗口数据内的不画线
//（防 markLine 落在类目轴范围外被裁剪或撑出空白延展）。
ZB.TREND_EVENTS = [];

// 模型/图表分类色取色（usage 双图与 sessions 错误图共用）：色值单一
// 事实源=theme.css --chart-1..6 令牌，经 ZB.PALETTE 运行时读取（T1b 起
// 原手抄 MODEL_COLORS/COLOR_OTHER 常量删除——CSS 变量 echarts 读不到的
// 问题由 PALETTE 桥接，改主题色零手工同步）。tip 色点类 .dot.c1..c6/
// cother 是 theme.css 契约类，与 --chart-1..6/--slate-deep-rgb 同源同序。
const chartColor = i => i >= 0 && i < 6 ? ZB.PALETTE.chart[i] : ZB.PALETTE.other;
// tip 色点类（.dot.c1..c6/cother；theme.css 契约类，与色序同源）
const segDotCls = i => i >= 0 && i < 6 ? 'c' + (i + 1) : 'cother';

// ============================================================
// 6. UI 动效与弹层
// ============================================================
// 计数直写终值（同步，签名不变）：IAB webview 节流态 rAF 不触发（实测
// visibilityState=visible 下 1180ms 不执行），动画驱动会让统计卡在非前台
// 加载时恒停留 "0"。数据可见性禁依赖动画帧。
// v6 innerHTML：fmt 出口可含自产标记（tokensHTML 的 .nb-u 单位 span）；
// 经此的 fmt（tokens/num/pct 族）只产自产标记/纯数字，无第三方注入面。
function countUp(el, target, fmtFn) {
  el.innerHTML = fmtFn(target);
}
ZB.anim = {
  countAll(root) {
    root.querySelectorAll('.val[data-count]').forEach(el =>
      countUp(el, Number(el.getAttribute('data-count')) || 0, ZB.fmt.tokensHTML));
  }
  // grow()（柱高/段宽 0→终值生长）已删：同样 rAF 驱动，IAB 节流态不触发导致
  // 图表恒 0（/usage 空白根因）；终值改由模板构建时内联 style 直落 DOM（data-h 仅留调试）。
};

// 详情弹层（会话异常详情共用）：ESC / 遮罩点击关闭
// v4.4：打开时 body 加 modal-open 锁背景滚动（overflow:hidden，样式在
// theme.css）；所有关闭路径（按钮/遮罩/ESC）都汇入 close()，单点移除。
ZB.modal = {
  open(titleHTML, bodyHTML) {
    this.close();
    document.body.classList.add('modal-open');
    const mask = document.createElement('div');
    mask.className = 'modal-mask';
    mask.innerHTML =
      '<div class="modal-box" role="dialog" aria-modal="true">' +
      '<div class="modal-head"><div><h2>' + titleHTML + '</h2></div>' +
      '<button class="modal-close" type="button" aria-label="关闭">✕</button></div>' +
      '<div class="modal-body">' + (bodyHTML || '<div class="skeleton" style="height:120px"></div>') + '</div></div>';
    mask.addEventListener('click', e => { if (e.target === mask) ZB.modal.close(); });
    mask.querySelector('.modal-close').addEventListener('click', () => ZB.modal.close());
    this._onKey = e => { if (e.key === 'Escape') ZB.modal.close(); };
    document.addEventListener('keydown', this._onKey);
    document.body.appendChild(mask);
    return mask.querySelector('.modal-body');
  },
  // v12 T3 退场：mask 加 .closing（CSS fadeout/boxexit 160ms，仅 opacity/
  // transform），animationend+setTimeout(190ms) 双通道移除——IAB webview 帧
  // 驱动事件可能不触发，定时器兜底；data-closing 防重入（ESC 两连按等）。
  // REDUCED 直落 remove：CSS 媒体查询停动画管不到 JS 的兜底计时。
  close() {
    document.body.classList.remove('modal-open');
    if (this._onKey) { document.removeEventListener('keydown', this._onKey); this._onKey = null; }
    document.querySelectorAll('.modal-mask').forEach(m => {
      if (m.dataset.closing === '1') return; // 退场中（等 animationend/兜底移除）
      if (REDUCED) { m.remove(); return; }
      m.dataset.closing = '1';
      m.classList.add('closing');
      let done = false;
      const finish = () => { if (done) return; done = true; m.remove(); };
      const fallback = setTimeout(finish, 190);
      // 双通道成对释放：animationend 先到即停兜底计时再 finish（finish 本幂等，
      // clearTimeout 只为消除空跑 timer 句柄）。mask/box 两动画同终时先到即移除。
      m.addEventListener('animationend', () => { clearTimeout(fallback); finish(); });
    });
  }
};

function emptySVG(kind) {
  // 渐变色走 CSS 令牌直连（DOM 内联 SVG 的 style 支持 var()）：--p90-rgb
  // 深青/--indigo-deep-rgb 深靛=原手抄深青/深靛的就近令牌（空态图标保持
  // 低饱和档次）。比 PALETTE 快照更优：随主题实时变，已渲染 DOM 无需重渲。
  const grad = '<defs><linearGradient id="eg" x1="0" y1="0" x2="48" y2="48">' +
    '<stop offset="0" style="stop-color:rgb(var(--p90-rgb))"/>' +
    '<stop offset="1" style="stop-color:rgb(var(--indigo-deep-rgb))"/></linearGradient></defs>';
  const shapes = {
    search: '<circle cx="20" cy="20" r="12"/><path d="M29 29l9 9"/><path d="M15 20h10M20 15v10"/>',
    chart: '<path d="M8 14h32M8 24h20M8 34h26"/><circle cx="40" cy="34" r="5"/>',
    doc: '<rect x="8" y="10" width="32" height="28" rx="4"/><path d="M16 20h16M16 28h10"/>'
  };
  return '<svg viewBox="0 0 48 48" width="64" height="64" fill="none" stroke="url(#eg)" stroke-width="2" stroke-linecap="round">' +
    grad + (shapes[kind] || shapes.doc) + '</svg>';
}
ZB.emptySVG = emptySVG;

// —— stat 卡共享模板（v19 自 pages.usage 闭包提升顶层：/projects 台账页
//    renderStats 复用同款模板与 countUp 入口，消灭第二套手拼 stat HTML）。
//    html 态（比率/日期等非 token 口径）：val 终值直写、不带 data-count；
//    数值态带 data-count 走 ZB.anim.countAll（同步直写终值，无 rAF 依赖）。
function sparkHTML(spark) {
  if (!Array.isArray(spark) || spark.length < 2) return '';
  let min = Infinity, max = -Infinity;
  for (const v of spark) { if (v < min) min = v; if (v > max) max = v; }
  if (!(max > 0)) return '';
  const span = max - min;
  const pts = spark.map((v, i) => {
    const x = (i / (spark.length - 1)) * 100;
    const y = span > 0 ? 28 - ((v - min) / span) * 28 : 14;
    return x.toFixed(2) + ',' + y.toFixed(2);
  });
  return '<div class="spark" aria-hidden="true">' +
    '<svg viewBox="0 0 100 28" preserveAspectRatio="none">' +
    '<polygon points="0,28 ' + pts.join(' ') + ' 100,28"></polygon>' +
    '<polyline points="' + pts.join(' ') + '"></polyline></svg></div>';
}

function statCard(s) {
  // html 态（v6 缓存占比等非 token 口径）：val 终值直写、不带 data-count
  // ——比率不经 countUp（其 fmt 假设 token 缩写；costCard 同款先例）。
  if (s.html !== undefined) {
    // v17 可选 s.tip：lbl 悬停口径标注（costCard 的 lbl title 先例通用化；
    // esc 后进属性，hover 零位移纯原生 tooltip）
    return '<div class="card stat"><div class="lbl"' +
      (s.tip ? ' title="' + ZB.esc(s.tip) + '"' : '') + '>' + ZB.esc(s.label) + '</div>' +
      '<div class="val">' + s.html + '</div>' +
      (s.extra ? '<div class="extra">' + s.extra + '</div>' : '') +
      sparkHTML(s.spark) + '</div>';
  }
  return '<div class="card stat"><div class="lbl"' +
    (s.tip ? ' title="' + ZB.esc(s.tip) + '"' : '') + '>' + ZB.esc(s.label) + '</div>' +
    '<div class="val" data-count="' + s.value + '">0</div>' +
    (s.extra ? '<div class="extra">' + s.extra + '</div>' : '') +
    sparkHTML(s.spark) + '</div>';
}

// 每页条数档位单一事实源：用户需求定 10/20 两档，加档只改此处（getPageSize
// 判定/setPageSize 校验/option 生成/onChange 归一四处引用，禁散布字面量）。
var PAGE_SIZE_OPTS = [10, 20];
// settings 页（settings.js）复用同一档位单一事实源（selector 选项与校验）。
ZB.pageSizeOpts = PAGE_SIZE_OPTS;

// 全局每页条数（分页统一化）：所有列表共享一份设置，10/20 两档、默认 20。
// 读写均 try 包裹——隐私模式/禁用存储抛异常禁炸整页渲染（zb-zoom 同款纪律）。
ZB.getPageSize = function () {
  let v = '';
  try { v = localStorage.getItem('zb-pagesize') || ''; } catch (e) { /* 读失败走缺省 20 */ }
  const n = Number(v);
  return PAGE_SIZE_OPTS.indexOf(n) >= 0 ? n : 20;
};
ZB.setPageSize = function (n) {
  try {
    localStorage.setItem('zb-pagesize', String(PAGE_SIZE_OPTS.indexOf(n) >= 0 ? n : 20));
  } catch (e) { /* 持久化失败不影响当次会话 */ }
};

// 公共分页条（无状态工厂）：kb/sessions 列表、详情弹窗两表、review 围栏/
// 报告列表与候选会话 pill 行复用。页码与翻页回调由调用方闭包持有。
// 条数选择器全局生效：onChange 先落全局值再走 onTurn(1)——回第 1 页是
// 既有翻页路径（onTurn(0) 会使旧回调切出负窗口 slice），调用方渲染时重读
// ZB.getPageSize() 即完成重排，无需独立 resize 回调。
// 单页（totalPages<=1）渲染轻量 pager：只含条数选择器、不含翻页按钮与页码
// ——选择器入口必须稳定存在（20→10 切档可翻出多页，change 仍触发 onTurn(1)
// 重渲染）；调用方因此去掉 totalPages>1 守卫无条件挂载。
ZB.makePager = function (page, totalPages, onTurn) {
  const pg = document.createElement('div');
  pg.className = 'pager';
  const ps = ZB.getPageSize();
  let selHtml = '<select class="pagesize-sel" aria-label="每页条数">';
  PAGE_SIZE_OPTS.forEach(n => {
    selHtml += '<option value="' + n + '"' + (ps === n ? ' selected' : '') + '>' + n + '</option>';
  });
  const psWrap = '<span class="ps-wrap"><span class="ps-lbl">每页</span>' + selHtml + '条</span>';
  if (totalPages <= 1) {
    pg.innerHTML = psWrap;
  } else {
    pg.innerHTML =
      '<button class="btn ghost sm" type="button"' + (page <= 1 ? ' disabled' : '') + '>上一页</button>' +
      '<span class="pagenum">第 ' + page + ' / ' + totalPages + ' 页</span>' +
      '<button class="btn ghost sm" type="button"' + (page >= totalPages ? ' disabled' : '') + '>下一页</button>' +
      psWrap;
    pg.children[0].addEventListener('click', () => onTurn(page - 1));
    pg.children[2].addEventListener('click', () => onTurn(page + 1));
  }
  pg.querySelector('.pagesize-sel').addEventListener('change', ev => {
    // 条数变化后旧页码无效：回第 1 页重渲染（重读全局条数）
    const n = Number(ev.target.value);
    ZB.setPageSize(PAGE_SIZE_OPTS.indexOf(n) >= 0 ? n : 20);
    // 同屏其余 pager 的选择器同步显示新档（弹窗两表与页面 pager 可同屏并存）
    document.querySelectorAll('.pagesize-sel').forEach(s => { s.value = String(ZB.getPageSize()); });
    onTurn(1);
  });
  return pg;
};

// 异常徽标（点击可弹详情）。label 统一走 ZB.zh.anomaly（ANOMALY_ZH 映射，
// 未知值回退原样）；下方分支只决定配色与 hover 提示。type 值域 = analyze.go
// anomaliesFor 常量 4 种 + 旧快照历史别名（main_over_300k/subagent_over_200k/
// near_hard_limit）+ 前向兼容形态（tool_error 单数、phantom 系）。
function anomalyPill(a, clickable) {
  const n = a.count || 0;
  let cls = 'gray', tip = '';
  if (a.type === 'ctx_over_discipline' || a.type === 'main_over_300k') {
    cls = 'orange';
    tip = '该会话存在 ' + n + ' 次单请求上下文 >300K（含缓存，缓存会重复计费，净输入见详情）';
  } else if (a.type === 'ctx_near_hardlimit' || a.type === 'near_hard_limit') {
    cls = 'red';
    tip = '该会话存在 ' + n + ' 次单请求 input ≥900K，接近模型 1M 上限';
  } else if (a.type === 'subagent_over_200k') {
    cls = 'orange';
    tip = '该会话（子代理）存在 ' + n + ' 次单请求上下文 >200K（含缓存读）';
  } else if (a.type === 'high_retry') {
    cls = 'orange';
    tip = '该会话重试 ' + n + ' 次，超过配置的上限';
  } else if (a.type === 'tool_errors' || a.type === 'tool_error') {
    tip = '该会话存在 ' + n + ' 次工具调用错误（tool_usage + part 双源口径）';
  } else if (a.type === 'phantom' || a.type === 'phantom_pure' || a.type === 'phantom_partial') {
    cls = 'phantom';
    tip = '连续请求上下文突增≥2.2 倍，多为缓存重复计费的虚高会话';
  }
  let label = ZB.zh.anomaly(a.type);
  if (n) label += ' ' + n;
  if (clickable) tip = (tip ? tip + '\n' : '') + '点击查看异常详情';
  return '<span class="pill ' + cls + (clickable ? ' click' : '') + '"' +
    (tip ? ' title="' + ZB.esc(tip) + '"' : '') +
    (clickable ? ' data-sid="' + ZB.esc(a._sid || '') + '"' : '') + '>' + ZB.esc(label) + '</span>';
}

// 徽标行容器：flex-wrap 防多徽标挤压换行破碎（sessions/usage 表格复用）。
function pillRow(pillsHTML) {
  return '<span class="pillrow">' + (pillsHTML || '') + '</span>';
}

// ============================================================
// 6b. 耗时明细（M3：会话弹窗「耗时」页签 + sessions 页耗时排行卡）
// ============================================================
// 模块级缓存跨弹窗重建存活（ZB.modal 每次 open 重建 DOM）：latTurnsCache
// sid→turns 列表响应、latTurnDetailCache sid\nturnId→单轮明细响应。明细库
// 只追加不回改，页面生命周期内缓存不产生陈旧读；键带 sid 不对 turn_id 全局
// 唯一性做假设。
const latTurnsCache = new Map();
const latTurnDetailCache = new Map();

// provider 展示形态：去 account: 前缀（provider_id 值域含 'account:xxx'）。
function latProvider(p) { return String(p == null ? '' : p).replace(/^account:/, ''); }
// 可空数值出口：null/undefined 显 —（0 是真实观测值，与缺失区分）。
function latDur(v) { return v == null ? '—' : ZB.fmt.dur(v); }
function latTok(v) { return v == null ? '—' : ZB.fmt.tokensHTML(v); }
// 状态上色：completed 正常灰字、error 琥珀 pill、其余（cancelled 等）灰 pill
// （中文映射走 ZB.zh.status，未知值回退原文，前向兼容契约）。
function latStatusHTML(status) {
  const s = String(status || '');
  if (!s || s === 'completed') return '<span class="sid">' + ZB.esc(ZB.zh.status(s) || '—') + '</span>';
  return '<span class="pill ' + (s === 'error' ? 'orange' : 'gray') + '">' + ZB.esc(ZB.zh.status(s)) + '</span>';
}

// 「耗时」页签：懒加载（首次激活才拉）+ 模块级缓存（重开弹窗不重拉）。
// 顶部摘要一行 + 轮次表；轮行点击展开单轮下钻（数据懒加载，见 toggleLatTurn）。
function renderLatencyPane(pane, sid) {
  if (pane.dataset.loaded === '1') return;
  pane.dataset.loaded = '1';
  pane.innerHTML = '<div class="skeleton" style="height:180px"></div>';
  const draw = d => {
    const turns = d.turns || [];
    if (!turns.length) {
      pane.innerHTML = '<div class="empty">' + emptySVG('doc') +
        '<p>该会话无轮次耗时数据（latency 库为空或旧数据未回填）</p></div>';
      return;
    }
    const agg = turns.reduce((a, t) => {
      a.dur += Number(t.duration_ms) || 0;
      a.req += Number(t.model_requests) || 0;
      a.reqDur += Number(t.model_duration_ms) || 0;
      a.tool += Number(t.tool_calls) || 0;
      a.toolDur += Number(t.tool_duration_ms) || 0;
      return a;
    }, { dur: 0, req: 0, reqDur: 0, tool: 0, toolDur: 0 });
    const su = Number(d.synced_until) || 0;
    const suD = su > 0 ? new Date(su) : null;
    const hm = suD && !isNaN(suD.getTime())
      ? String(suD.getHours()).padStart(2, '0') + ':' + String(suD.getMinutes()).padStart(2, '0') : '—';
    pane.innerHTML =
      '<div class="lat-summary">' +
      '<span>总时长 <b>' + ZB.fmt.dur(agg.dur) + '</b></span>' +
      '<span>总轮数 <b>' + ZB.fmt.num(turns.length) + '</b></span>' +
      '<span>请求 <b>' + ZB.fmt.num(agg.req) + '</b> 次 / <b>' + ZB.fmt.dur(agg.reqDur) + '</b></span>' +
      '<span>工具 <b>' + ZB.fmt.num(agg.tool) + '</b> 次 / <b>' + ZB.fmt.dur(agg.toolDur) + '</b></span>' +
      '<span>数据截止 <b>' + hm + '</b><span class="sid" title="synced_until 之后的新轮次由 ZCode db 实时补尾">（实时补尾）</span></span>' +
      '</div>' +
      '<div class="tablewrap"><table class="lat-table"><thead><tr>' +
      '<th>轮#</th><th>状态</th><th class="num">时长</th><th class="num">TTFT</th>' +
      '<th class="num">请求（次数/总时长）</th><th class="num">工具（次数/总时长）</th>' +
      '<th class="num">tokens（入/出）</th></tr></thead><tbody>' +
      turns.map(t =>
        '<tr class="lat-turn" data-turnid="' + ZB.esc(t.turn_id || '') + '" title="点击展开该轮模型/工具明细">' +
        '<td class="mono">' + ZB.esc(t.seq) + '</td>' +
        '<td>' + latStatusHTML(t.status) + '</td>' +
        '<td class="num">' + latDur(t.duration_ms) + '</td>' +
        '<td class="num">' + latDur(t.ttft_ms) + '</td>' +
        '<td class="num">' + ZB.esc(t.model_requests || 0) + ' / ' + ZB.fmt.dur(t.model_duration_ms) + '</td>' +
        '<td class="num">' + ZB.esc(t.tool_calls || 0) + ' / ' + ZB.fmt.dur(t.tool_duration_ms) + '</td>' +
        '<td class="num">' + latTok(t.input_tokens) + ' / ' + latTok(t.output_tokens) + '</td></tr>' +
        '<tr class="lat-turn-detail" hidden><td colspan="7"><div class="lat-turn-detail-body"></div></td></tr>'
      ).join('') +
      '</tbody></table></div>';
    // 行点击委托绑在 pane 上：pane 随弹窗重建，绑定不残留（tbody 重建同生命周期）。
    pane.addEventListener('click', ev => {
      const tr = ev.target.closest('tr.lat-turn');
      if (tr) toggleLatTurn(pane, sid, tr);
    });
  };
  const cached = latTurnsCache.get(sid);
  if (cached) { draw(cached); return; }
  ZB.api.get('/api/sessions/' + encodeURIComponent(sid) + '/turns').then(r => {
    if (!r.ok) {
      pane.innerHTML = '<div class="empty"><p>耗时数据加载失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>';
      return;
    }
    latTurnsCache.set(sid, r.data);
    draw(r.data);
  }).catch(e => {
    pane.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>';
  });
}

// 轮行展开/收起：明细按 sid+turn_id 懒加载+缓存；再次点击收起（数据保留）。
function toggleLatTurn(pane, sid, tr) {
  const detail = tr.nextElementSibling;
  if (!detail || !detail.classList.contains('lat-turn-detail')) return;
  const opening = detail.hidden;
  detail.hidden = !opening;
  tr.classList.toggle('open', opening);
  if (!opening || detail.dataset.loaded === '1') return;
  detail.dataset.loaded = '1';
  const body = detail.querySelector('.lat-turn-detail-body');
  body.innerHTML = '<div class="skeleton" style="height:60px"></div>';
  const turnId = tr.getAttribute('data-turnid') || '';
  const draw = d => { body.innerHTML = latTurnDetailHTML(d); };
  const cached = latTurnDetailCache.get(sid + '\n' + turnId);
  if (cached) { draw(cached); return; }
  // turnId 是 URL 段：encodeURIComponent（uuid 含连字符安全，兜底其余字符）
  ZB.api.get('/api/sessions/' + encodeURIComponent(sid) + '/turns/' + encodeURIComponent(turnId)).then(r => {
    if (!r.ok) {
      body.innerHTML = '<div class="sid">明细加载失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</div>';
      return;
    }
    latTurnDetailCache.set(sid + '\n' + turnId, r.data);
    draw(r.data);
  }).catch(e => { body.innerHTML = '<div class="sid">明细请求失败: ' + ZB.esc(String(e)) + '</div>'; });
}

// 单轮下钻两小表：模型请求（provider 去 account: 前缀）与工具调用；长字段
// （model_id/provider/error_type）走 .lat-ell CSS ellipsis，禁 JS 截断。
function latTurnDetailHTML(d) {
  const nul = v => v == null ? '—' : v;
  const models = d.models || [];
  const tools = d.tools || [];
  return '<div class="lat-sub"><h4>模型请求 · 共 ' + models.length + '</h4>' +
    (models.length ?
      '<div class="tablewrap"><table class="lat-subtable"><thead><tr>' +
      '<th>模型</th><th>代理</th><th>Provider</th><th>状态</th>' +
      '<th class="num">时长</th><th class="num">TTFT</th><th class="num">重试</th></tr></thead><tbody>' +
      models.map(m =>
        '<tr><td class="mono lat-ell" title="' + ZB.esc(nul(m.model_id)) + '">' + ZB.esc(nul(m.model_id)) + '</td>' +
        '<td>' + ZB.esc(ZB.zh.agent(nul(m.agent))) + '</td>' +
        '<td class="mono lat-ell" title="' + ZB.esc(latProvider(m.provider_id)) + '">' + ZB.esc(latProvider(m.provider_id)) + '</td>' +
        '<td>' + latStatusHTML(m.status) + '</td>' +
        '<td class="num">' + latDur(m.duration_ms) + '</td>' +
        '<td class="num">' + latDur(m.ttft_ms) + '</td>' +
        '<td class="num">' + ZB.esc(nul(m.retry_count)) + '</td></tr>').join('') +
      '</tbody></table></div>' : '<div class="sid">无模型请求记录</div>') +
    '</div>' +
    '<div class="lat-sub"><h4>工具调用 · 共 ' + tools.length + '</h4>' +
    (tools.length ?
      '<div class="tablewrap"><table class="lat-subtable"><thead><tr>' +
      '<th>工具</th><th>状态</th><th class="num">时长</th><th class="num">exit</th>' +
      '<th>截断</th><th>错误类型</th></tr></thead><tbody>' +
      tools.map(t =>
        '<tr><td class="mono">' + ZB.esc(nul(t.tool_name)) + '</td>' +
        '<td>' + latStatusHTML(t.status) + '</td>' +
        '<td class="num">' + latDur(t.duration_ms) + '</td>' +
        '<td class="num">' + ZB.esc(nul(t.exit_code)) + '</td>' +
        '<td>' + (Number(t.truncated) > 0
          ? '<span class="pill orange" title="输出被截断">截断</span>'
          : '<span class="sid">—</span>') + '</td>' +
        '<td class="mono lat-ell" title="' + ZB.esc(nul(t.error_type)) + '">' + ZB.esc(nul(t.error_type)) + '</td></tr>').join('') +
      '</tbody></table></div>' : '<div class="sid">无工具调用记录</div>') +
    '</div>';
}

// —— sessions 页「会话耗时排行」折叠卡（静态 DOM 在 sessions.html）——
// 数据装载：perf 双端点并行拉、两列独立渲染（一端失败另一列不受影响）。
function loadPerfRank(card) {
  const sEl = card.querySelector('#perf-sessions');
  const tEl = card.querySelector('#perf-tools');
  sEl.innerHTML = tEl.innerHTML = '<div class="skeleton" style="height:160px"></div>';
  ZB.api.get('/api/perf/sessions?days=7&limit=50').then(r => {
    sEl.innerHTML = !r.ok
      ? '<div class="empty"><p>加载失败（' + r.code + '）：' + ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>'
      : perfSessionsHTML(r.data);
  }).catch(e => { sEl.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>'; });
  ZB.api.get('/api/perf/tools?days=7').then(r => {
    tEl.innerHTML = !r.ok
      ? '<div class="empty"><p>加载失败（' + r.code + '）：' + ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>'
      : perfToolsHTML(r.data);
  }).catch(e => { tEl.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>'; });
}

// 会话排行表：title 缺失回退 session_id；闲时/子会话徽标内联会话列；超长
// 标题走 .perf-ell CSS ellipsis（title 属性悬停全名，禁 JS 截断）；总时长粗体。
function perfSessionsHTML(d) {
  const rows = d.sessions || [];
  if (!rows.length) return '<div class="empty">' + emptySVG('chart') + '<p>近 7 天无会话耗时数据（latency 库为空）</p></div>';
  return '<h3>会话 · 总时长降序 · 共 ' + rows.length + '</h3>' +
    '<div class="tablewrap"><table class="perftable"><thead><tr>' +
    '<th>会话</th><th class="num">轮数</th><th class="num">请求时长</th>' +
    '<th class="num">工具时长</th><th class="num">总时长</th></tr></thead><tbody>' +
    rows.map((s, i) => {
      const label = (s.title && String(s.title).trim()) || s.session_id;
      const badges = (s.offpeak ? '<span class="pill orange" title="闲时任务会话">闲时</span> ' : '') +
        (s.is_subagent ? '<span class="pill gray" title="子代理会话">子</span> ' : '');
      return '<tr data-sid="' + ZB.esc(s.session_id) + '" title="点击查看会话详情">' +
        '<td class="perf-cell"><span class="sid">' + (i + 1) + '</span> ' + badges +
        '<span class="perf-ell" title="' + ZB.esc(label) + '">' + ZB.esc(label) + '</span></td>' +
        '<td class="num">' + ZB.esc(s.turns || 0) + '</td>' +
        '<td class="num">' + ZB.fmt.dur(s.model_duration_ms) + '</td>' +
        '<td class="num">' + ZB.fmt.dur(s.tool_duration_ms) + '</td>' +
        '<td class="num perf-total">' + ZB.fmt.dur(s.total_duration_ms) + '</td></tr>';
    }).join('') +
    '</tbody></table></div>';
}

// 工具排行表：p50/p90 浮点分位值由 fmt.dur 内部归一（IEEE754 长尾不入显示）。
function perfToolsHTML(d) {
  const rows = d.tools || [];
  if (!rows.length) return '<div class="empty">' + emptySVG('chart') + '<p>近 7 天无工具耗时数据（latency 库为空）</p></div>';
  return '<h3>工具 · 共 ' + rows.length + '</h3>' +
    '<div class="tablewrap"><table class="perftable"><thead><tr>' +
    '<th>工具名</th><th class="num">次数</th><th class="num">总时长</th>' +
    '<th class="num">P50</th><th class="num">P90</th><th class="num">最大</th>' +
    '<th class="num">错误数</th></tr></thead><tbody>' +
    rows.map(t =>
      '<tr><td class="mono">' + ZB.esc(t.tool_name || '—') + '</td>' +
      '<td class="num">' + ZB.fmt.num(t.count || 0) + '</td>' +
      '<td class="num">' + ZB.fmt.dur(t.total_ms) + '</td>' +
      '<td class="num">' + ZB.fmt.dur(t.p50_ms) + '</td>' +
      '<td class="num">' + ZB.fmt.dur(t.p90_ms) + '</td>' +
      '<td class="num">' + ZB.fmt.dur(t.max_ms) + '</td>' +
      '<td class="num' + (Number(t.errors) > 0 ? ' warnv' : '') + '">' + ZB.fmt.num(t.errors || 0) + '</td></tr>').join('') +
    '</tbody></table></div>';
}

// 会话异常详情弹层（sessions 行徽标与 usage top 会话徽标共用；数据源
// /api/sessions/{id}/anomalies，契约 v2：水位四卡 + 超限请求表 + 错误分类）。
// v3 P4：超限/错误两表各自分页 10 条/页；错误表加自愈（healed）与教训
// 提示（lesson_hint）列；分类列中文为主、英文原码 .sid 小字对照。
function openSessionAnomaly(sid) {
  const body = ZB.modal.open('会话异常详情', '');
  body.innerHTML = '<div class="skeleton" style="height:160px"></div>';
  ZB.api.get('/api/sessions/' + encodeURIComponent(sid) + '/anomalies').then(r => {
    if (!r.ok) {
      body.innerHTML = '<div class="empty"><p>详情加载失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>';
      return;
    }
    const d = r.data, tk = d.token || {};
    const card = (l, v, sub) => '<div class="card stat"><div class="lbl">' + l + '</div>' +
      '<div class="val" data-count="' + (Number(v) || 0) + '">0</div>' + (sub ? '<div class="extra">' + sub + '</div>' : '') + '</div>';
    const overflows = d.overflow_requests || [];
    const errors = d.errors || [];
    const summary = (d.error_summary || []).map(s =>
      '<span class="pill orange">' + ZB.esc(ZB.zh.category(s.category)) + ' ' + ZB.esc(s.count) + '</span>').join(' ');
    // v18 缓存读合计带占比（分母=该会话输入合计；分母 0 不显后缀）。
    const sumIn = Number(tk.sum_in) || 0;
    const crSub = sumIn > 0 ? '占输入 ' + ZB.fmt.pct((Number(tk.sum_cache_read) || 0) / sumIn) : '';
    // 静态头部一次成型；两表体留在独立容器，翻页只重渲对应区（水位卡计数动画不重放）。
    // M3：内容拆「异常/耗时」双页签（复用 .seg 段控件），异常页签保持原
    // 结构；耗时页签首次激活才拉 /api/sessions/{id}/turns（懒加载+模块级缓存）。
    body.innerHTML =
      '<div class="modal-tabs"><div class="seg">' +
      '<button type="button" class="modal-tab active" data-pane="anomaly">异常</button>' +
      '<button type="button" class="modal-tab" data-pane="latency">耗时</button></div></div>' +
      '<div class="modal-pane" data-pane="anomaly">' +
      '<div class="sub" style="margin-bottom:10px">' + ZB.esc(d.title || '') +
      ' · ' + ZB.esc(ZB.zh.agent(d.agent_kind)) + ' · ' + ZB.esc(d.model || '') + ' · <span class="sid">' + ZB.esc(d.session_id) + '</span></div>' +
      '<div class="grid">' +
      card('上下文峰值', tk.peak_input, ZB.esc(tk.peak_time || '')) +
      card('超限请求（>300K）', tk.over_300k_requests, '按请求粒度计') +
      card('近上限（≥900K）', tk.over_900k_requests, '模型上限 1M') +
      card('净输入', tk.non_cache_total, '去掉缓存重复计，只算真正新写') +
      '</div>' +
      '<div class="grid" style="margin-top:10px">' +
      card('输入合计', tk.sum_in, '') + card('输出合计', tk.sum_out, '') +
      card('缓存读合计', tk.sum_cache_read, crSub) +
      card('请求数', tk.requests, '轮次 ' + ZB.esc(tk.turns || 0)) +
      '</div>' +
      '<div class="ov-sec"></div><div class="err-sec"></div></div>' +
      '<div class="modal-pane" data-pane="latency" hidden></div>';
    // 页签切换：active 类 + hidden 属性双态；耗时页签惰性渲染（renderLatencyPane
    // 内部有 loaded 哨兵，重复点击不重拉）。
    body.querySelectorAll('.modal-tab').forEach(btn => {
      btn.addEventListener('click', () => {
        if (btn.classList.contains('active')) return;
        const pane = btn.getAttribute('data-pane');
        body.querySelectorAll('.modal-tab').forEach(b => b.classList.toggle('active', b === btn));
        body.querySelectorAll('.modal-pane').forEach(p => { p.hidden = p.getAttribute('data-pane') !== pane; });
        if (pane === 'latency') renderLatencyPane(body.querySelector('.modal-pane[data-pane="latency"]'), sid);
      });
    });
    let ovPage = 1, errPage = 1;

    function renderOverflow() {
      const sec = body.querySelector('.ov-sec');
      if (!overflows.length) { sec.textContent = ''; return; }
      const per = ZB.getPageSize(); // 全局每页条数（与页面列表共享一份设置）
      const totalPages = Math.max(1, Math.ceil(overflows.length / per));
      if (ovPage > totalPages) ovPage = totalPages;
      // v18 缓存读单元格带占比小字（分母=该请求输入；分母 0 不显后缀）。
      const rows = overflows.slice((ovPage - 1) * per, ovPage * per).map(o =>
        '<tr><td class="mono">' + ZB.esc(o.time) + '</td><td>' + ZB.esc(o.model) + '</td>' +
        '<td class="num warnv" title="单次请求输入超 300K">' + ZB.fmt.tokensHTML(o.input) + '</td>' +
        '<td class="num">' + ZB.fmt.tokensHTML(o.cache_read) +
          (Number(o.input) > 0 ? ' <span class="sid">(' + ZB.fmt.pct((Number(o.cache_read) || 0) / o.input) + ')</span>' : '') + '</td>' +
        '<td class="num">' + ZB.fmt.tokensHTML(o.non_cache) + '</td>' +
        '<td>' + ZB.esc(ZB.zh.agent(o.agent)) + (o.phantom ? ' <span class="pill phantom" title="连续请求上下文突增≥2.2 倍，多为缓存重复计费的虚高会话">疑似重复计费</span>' : '') + '</td></tr>').join('');
      sec.innerHTML = '<h3 style="margin:16px 0 6px">超大请求（输入&gt;300K）· 共 ' + overflows.length + ' 条</h3>' +
        '<div class="tablewrap"><table><thead><tr><th>时间</th><th>模型</th><th class="num">输入</th><th class="num">缓存读</th><th class="num">新输入</th><th>代理</th></tr></thead><tbody>' +
        rows + '</tbody></table></div>';
      sec.appendChild(ZB.makePager(ovPage, totalPages, p => { ovPage = p; renderOverflow(); })); // 无条件挂载：单页轻量 pager 保留条数选择器入口
    }

    function renderErrors() {
      const sec = body.querySelector('.err-sec');
      if (!errors.length) { sec.textContent = ''; return; }
      const per = ZB.getPageSize(); // 全局每页条数（与页面列表共享一份设置）
      const totalPages = Math.max(1, Math.ceil(errors.length / per));
      if (errPage > totalPages) errPage = totalPages;
      const rows = errors.slice((errPage - 1) * per, errPage * per).map(e =>
        '<tr><td class="mono">' + ZB.esc(e.time) + '</td><td>' + ZB.esc(e.tool) + '</td>' +
        '<td><span class="pill orange">' + ZB.esc(ZB.zh.category(e.category)) + '</span>' +
        '<div class="sid">' + ZB.esc(e.category) + '</div></td>' + // 中文为主+英文原码对照
        '<td style="max-width:340px"><span class="mono" style="font-size:0.75rem">' + ZB.esc(e.message) + '</span>' +
        (e.target ? '<div class="sid">' + ZB.esc(e.target) + '</div>' : '') + '</td>' +
        '<td>' + (e.healed
          ? '<span class="pill green" title="错误后 5 分钟内同工具出现成功调用">自动恢复</span>'
          : '<span class="pill orange" title="错误后 5 分钟内无同工具成功调用">未恢复</span>') + '</td>' +
        '<td>' + (e.lesson_hint
          ? '<span class="sid" style="white-space:normal" title="出错前 3 天内知识库新增的相关教训条数">' + ZB.esc(e.lesson_hint) + '</span>'
          : '<span class="sid">—</span>') + '</td>' +
        '<td>' + ZB.esc(ZB.zh.status(e.status)) + '</td></tr>').join(''); // 状态中文映射，未知值回退原样
      sec.innerHTML = '<h3 style="margin:16px 0 6px">错误明细（按 tool_usage 分类）· 共 ' + errors.length + ' 条</h3>' +
        '<div style="margin-bottom:8px">' + summary + '</div>' +
        '<div class="tablewrap"><table><thead><tr><th>时间</th><th>工具</th><th>分类</th><th>信息 / 目标</th><th>自愈</th><th>教训</th><th>状态</th></tr></thead><tbody>' +
        rows + '</tbody></table></div>';
      sec.appendChild(ZB.makePager(errPage, totalPages, p => { errPage = p; renderErrors(); })); // 无条件挂载：单页轻量 pager 保留条数选择器入口
    }

    renderOverflow();
    renderErrors();
    ZB.anim.countAll(body);
  }).catch(e => {
    body.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>';
  });
}
ZB.openSessionAnomaly = openSessionAnomaly;
ZB.bindPillClicks = function (rootEl) {
  rootEl.addEventListener('click', ev => {
    const pill = ev.target.closest('.pill.click[data-sid]');
    if (pill && pill.getAttribute('data-sid')) openSessionAnomaly(pill.getAttribute('data-sid'));
  });
};

// ============================================================
// 7. 页面控制器
// ============================================================
const pages = {};

// ------------------------- kb（知识库·v3 三分栏） -------------------------
// 三栏（review 待审核入库 / lessons 错误教训 / knowledge 知识库方案）统一
// 「浏览/检索 → 前端分页（每页 10/20 条全局可选，默认 20）→ 手风琴数据块」
// 视图；候选栏全量拉取后前端做大小写不敏感 substring 过滤，lessons/knowledge
// 走服务端 q（契约 v2）。
pages.kb = function () {
  const COLS = {
    review: { ph: '搜候选证据关键词' },
    lessons: { ph: '搜教训摘要/根因关键词' },
    knowledge: { ph: '搜方案名/摘要关键词' },
    env: { ph: '搜环境事实/主机/命令关键词' }
  };
  const SHARDS = ['general', 'cpp', 'windows', 'toolchain', 'zcode', 'experiment'];
  // 知识六域（testdata/knowledge/INDEX.md 域名即 shard 存储值，store 侧同名
  // 直存）+「未分类」兜底；与新增知识表单/知识候选采纳表单共用单一事实源。
  const KNOW_SHARDS = ['语言与框架生态', '交叉编译与构建', '示例领域', '虚拟化与模拟', '工具与平台特性', 'CPU 架构与国产平台', '未分类'];

  let col = 'lessons'; // 当前分栏（缺省错误教训）
  let lastQ = '';      // 生效中的检索词（''=浏览态）
  let page = 1;        // 当前页（1 起）
  let openKey = '';    // 手风琴：当前展开条目 key（同栏仅一条，翻页保持）
  let allRows = [];    // 当前栏检索/过滤后全量（前端分页数据源）
  let notice = '';     // 跨重渲染存活的操作回执（提交/采纳/拒绝结果），renderPage 拼接展示

  // —— T2 排序（纯前端视图变换，不改分页/计数语义）——
  // lessons 两键：date（date_norm）/hits（hit_count），默认日期倒序；
  // knowledge 单键 id（自增主键=入库先后序），默认倒序（最新在前）。
  // localStorage 记忆格式 'date'/'date-asc'/'hits'/'hits-asc'、'id'/'id-asc'
  // （无 -asc 后缀=倒序）；读失败/非法值走默认。
  let lessonSort = { key: 'date', desc: true };
  let knowDesc = true;
  try {
    const lv = localStorage.getItem('zb-kb-lesson-sort');
    if (lv === 'date' || lv === 'date-asc' || lv === 'hits' || lv === 'hits-asc') {
      lessonSort = { key: lv.replace(/-asc$/, ''), desc: lv.indexOf('-asc') < 0 };
    }
    knowDesc = localStorage.getItem('zb-kb-know-sort') !== 'id-asc';
  } catch (e) { }

  const input = document.getElementById('q');
  const goBtn = document.getElementById('go');
  const statusEl = document.getElementById('status');
  const resultsEl = document.getElementById('results');
  const sortbarEl = document.getElementById('sortbar');
  const colBtns = {
    review: document.getElementById('col-review'),
    lessons: document.getElementById('col-lessons'),
    knowledge: document.getElementById('col-knowledge'),
    env: document.getElementById('col-env')
  };

  // 深链（可选）：#col=review|lessons|knowledge|env；replaceState 不污染历史栈
  const hm = /^#col=(review|lessons|knowledge|env)$/.exec(location.hash);
  if (hm) col = hm[1];
  input.placeholder = COLS[col].ph;
  Object.keys(colBtns).forEach(k => colBtns[k].classList.toggle('active', k === col));
  Object.keys(colBtns).forEach(k => colBtns[k].addEventListener('click', () => setCol(k)));
  renderSortbar();

  // 切栏：清空搜索词与页码重载（搜索态不跨栏携带）；操作回执随场景失效
  function setCol(c) {
    if (col === c) return;
    col = c;
    lastQ = '';
    page = 1;
    openKey = '';
    notice = '';
    input.value = '';
    input.placeholder = COLS[c].ph;
    Object.keys(colBtns).forEach(k => colBtns[k].classList.toggle('active', k === c));
    renderSortbar();
    try { history.replaceState(null, '', '#col=' + c); } catch (e) { /* file:// 等场景忽略 */ }
    load();
  }

  // 「确定」与回车等效；q='' 允许（=回到浏览态）
  function search() {
    lastQ = input.value.trim();
    page = 1;
    openKey = '';
    notice = '';
    load();
  }
  input.addEventListener('keydown', e => { if (e.key === 'Enter') search(); });
  goBtn.addEventListener('click', search);

  function fail(r) {
    statusEl.textContent = '错误: ' + (r && r.data && r.data.error ? r.data.error : '请求失败');
    resultsEl.textContent = '';
  }

  // 候选可搜文本=全部字段（证据/签名/建议分片等文本 + 计数等数字转串并入；
  // knowledge 候选追加 kind/标题/摘要，使「知识」与标题词可命中）
  function candText(c) {
    return [c.signature, c.representative, c.suggested_shard, c.status, c.created,
      String(c.id), String(c.count), String(c.sessions_count), c.kind, c.title, c.summary].join('\n');
  }

  function load() {
    statusEl.textContent = lastQ ? '检索中…' : '浏览加载中…';
    resultsEl.innerHTML = '<div class="card">' +
      '<div class="skeleton" style="height:52px;margin:8px 0"></div>'.repeat(3) + '</div>';
    if (col === 'review') {
      ZB.api.get('/api/candidates?status=candidate').then(r => {
        if (!r.ok) return fail(r);
        let rows = r.data.candidates || [];
        if (lastQ) {
          const ql = lastQ.toLowerCase();
          rows = rows.filter(c => candText(c).toLowerCase().indexOf(ql) >= 0);
        }
        settle(rows);
      }).catch(e => { statusEl.textContent = '请求失败: ' + e; resultsEl.textContent = ''; });
    } else {
      // lessons/knowledge/env 免 q 浏览已有；拉全 200 条供前端分页
      const url = (col === 'lessons' ? '/api/lessons'
        : col === 'env' ? '/api/env' : '/api/knowledge') +
        '?q=' + encodeURIComponent(lastQ) + '&limit=200';
      ZB.api.get(url).then(r => {
        if (!r.ok) return fail(r);
        settle(r.data.results || []);
      }).catch(e => { statusEl.textContent = '请求失败: ' + e; resultsEl.textContent = ''; });
    }
  }

  // lessons 比较器（T2）：主键受方向控制；date 键空 date_norm 恒排尾
  // （升序排头会让缺日期条目压住正常序），tie-break 与频次键次键均取
  // 「新/高频优先」展示惯性（不随方向翻转，sessions cmpRows 同思路）。
  function cmpLessons(a, b) {
    const da = a.date_norm || '', db = b.date_norm || '';
    if (lessonSort.key === 'date') {
      if (!da && !db) return (b.hit_count || 0) - (a.hit_count || 0);
      if (!da) return 1;
      if (!db) return -1;
      let c = da < db ? -1 : da > db ? 1 : 0;
      if (lessonSort.desc) c = -c;
      return c || (b.hit_count || 0) - (a.hit_count || 0);
    }
    const ha = a.hit_count || 0, hb = b.hit_count || 0;
    let c = ha < hb ? -1 : ha > hb ? 1 : 0;
    if (lessonSort.desc) c = -c;
    return c || (da > db ? -1 : da < db ? 1 : 0); // 次键日期倒序（空=最旧恒排尾）
  }

  // knowledge 比较器：id 自增主键=入库先后序，倒序即最新入库在前。
  function cmpKnow(a, b) {
    const ia = a.id || 0, ib = b.id || 0;
    return knowDesc ? ib - ia : ia - ib;
  }

  function sortAllRows() {
    if (col === 'lessons') allRows = allRows.slice().sort(cmpLessons);
    else if (col === 'knowledge') allRows = allRows.slice().sort(cmpKnow);
  }

  function settle(rows) {
    allRows = rows;
    sortAllRows();
    const totalPages = Math.max(1, Math.ceil(allRows.length / ZB.getPageSize()));
    if (page > totalPages) page = totalPages; // 数据变短（忽略/入库后）页码收敛
    renderPage();
  }

  // 排序条（T2）：lessons=「日期/频次」两键、knowledge=「入库时间」单键、
  // review 无排序隐藏。点击已激活键翻转方向、点另一键切换并默认倒序；排序
  // 变化 page=1（sessions 先例）。方向指示=CSS border 三角（零基线抖动）。
  function renderSortbar() {
    if (!sortbarEl) return;
    // review/env 无排序键（review 无序；env 服务端已按 hit_count 降序下发）
    if (col === 'review' || col === 'env') { sortbarEl.style.display = 'none'; return; }
    sortbarEl.style.display = '';
    const btn = (key, label, active) =>
      '<button class="kb-sort' + (active ? ' active' : '') + '" type="button" data-key="' + key + '">' +
      label + '<span class="kb-sort-arrow"></span></button>';
    sortbarEl.innerHTML = '<span class="kb-sort-label">排序</span>' + (col === 'lessons'
      ? btn('date', '日期', lessonSort.key === 'date') + btn('hits', '频次', lessonSort.key === 'hits')
      : btn('id', '入库时间', true)) +
      // 新增知识入口仅知识方案栏渲染（T3 知识入库通道）；独立类名不入
      // .kb-sort 集合，防上面排序点击绑定误挂（data-key 为空的假排序键）。
      (col === 'knowledge'
        ? '<button class="kb-know-add" id="know-add" type="button">＋ 新增知识</button>' : '');
    const addBtn = sortbarEl.querySelector('#know-add');
    if (addBtn) addBtn.addEventListener('click', openKnowForm);
    sortbarEl.querySelectorAll('.kb-sort').forEach(b => {
      const k = b.getAttribute('data-key');
      const active = col === 'lessons' ? lessonSort.key === k : true;
      const desc = col === 'lessons' ? lessonSort.desc : knowDesc;
      b.classList.toggle('sort-desc', active && desc);
      b.classList.toggle('sort-asc', active && !desc);
      b.addEventListener('click', () => {
        if (col === 'lessons') {
          if (lessonSort.key === k) lessonSort.desc = !lessonSort.desc;
          else lessonSort = { key: k, desc: true };
          try { localStorage.setItem('zb-kb-lesson-sort', lessonSort.key + (lessonSort.desc ? '' : '-asc')); } catch (e) { }
        } else {
          knowDesc = !knowDesc;
          try { localStorage.setItem('zb-kb-know-sort', knowDesc ? 'id' : 'id-asc'); } catch (e) { }
        }
        page = 1;
        sortAllRows();
        renderPage();
        renderSortbar();
      });
    });
  }

  function itemKey(r) { return col === 'review' ? 'c' + r.id : String(r.entry_id); }

  // 手风琴：展开新的自动收起旧的（同栏同时只展开一条）
  function toggleItem(key, itemEl) {
    const wasOpen = openKey === key;
    openKey = wasOpen ? '' : key;
    resultsEl.querySelectorAll('.kb-item.open').forEach(el => el.classList.remove('open'));
    if (!wasOpen) {
      itemEl.classList.add('open');
      fillBody(itemEl);
    }
  }

  // 展开时按栏填充详情（每个 body 只填一次；重渲染重建 DOM 自然重新拉取）
  function fillBody(itemEl) {
    const body = itemEl.querySelector('.kb-item-body');
    if (!body || body.dataset.loaded === '1') return;
    const row = allRows.filter(r => itemKey(r) === itemEl.dataset.key)[0];
    if (!row) return;
    if (col === 'review') fillCandidateBody(body, row);
    else if (col === 'lessons') fillLessonBody(body, row);
    else if (col === 'env') fillEnvBody(body, row);
    else fillKnowledgeBody(body, row);
    body.dataset.loaded = '1';
  }

  // md=true 时值容器换型 div.v.md-body（Markdown 渲染区）；缺省 false 保持
  // pre.v 纯文本行为不变（kv 为 kb 三栏共用，走参数化不加新函数）。
  function kv(label, valueHTML, md) {
    const open = md ? '<div class="v md-body">' : '<pre class="v">';
    const close = md ? '</div>' : '</pre>';
    return '<div class="kv"><span class="k">' + label + '</span>' + open + valueHTML + close + '</div>';
  }

  // 错误教训详情：body 契约「编号 | 日期 | 摘要 | 根因 | 正确模式」竖线分隔；
  // 段数不足 5（历史脏数据/自由文本）回退整段展示，不丢信息。
  // 各段值走 ZB.md（管道拆分保留，段内行内元素 md 化）；搜索高亮弃 ZB.mark
  // 预注入（mark 标签会被 md 的前置 escape 破坏），渲染后 markText 统一做。
  function fillLessonBody(body, r) {
    const parts = String(r.body || '').split(' | ');
    let html;
    if (parts.length >= 5) {
      html = kv('摘要', ZB.md(parts[2]), true) +
        kv('根因', ZB.md(parts[3]), true) +
        kv('正确模式', ZB.md(parts.slice(4).join(' | ')), true);
    } else {
      html = kv('摘要全文', ZB.md(r.body || ''), true);
    }
    html += '<div class="kb-item-meta" style="margin-top:9px">分片 ' + ZB.esc(r.shard) +
      ' · ' + ZB.esc(r.date_raw || '') + ' · 命中 ' + ZB.esc(r.hit_count) + ' 次 · 编号 ' + ZB.esc(r.ref || '—') + '</div>';
    body.innerHTML = html;
    ZB.markText(body, lastQ);
  }

  // 知识库详情：摘要全文+别名列表+全文（full=1 懒加载，沿用 v2 契约）；
  // 摘要与全文走 ZB.md；别名 pills 不 md 化（设计决策：pills 保持纯文本）。
  function fillKnowledgeBody(body, r) {
    const aliases = String(r.aliases || '').split(/[;,，；]/).map(s => s.trim()).filter(Boolean);
    body.innerHTML = kv('摘要', ZB.md(r.summary || ''), true) +
      '<div class="kv"><span class="k">别名</span><div class="pillrow">' +
      (aliases.length
        ? aliases.map(a => '<span class="pill cyan">' + ZB.mark(ZB.esc(a), lastQ) + '</span>').join('')
        : '<span class="muted">—</span>') + '</div></div>' +
      '<div class="kv"><span class="k">全文</span><div class="v md-body" data-full="1">加载中…</div></div>';
    ZB.markText(body, lastQ);
    ZB.api.get('/api/knowledge?q=' + encodeURIComponent(lastQ) + '&full=1&limit=200').then(rr => {
      const box = body.querySelector('[data-full]');
      if (!box) return;
      const hit = ((rr.data && rr.data.results) || []).filter(x => x.entry_id === r.entry_id)[0];
      box.innerHTML = hit && hit.body ? ZB.md(hit.body) : '（全文不可用）';
      ZB.markText(box, lastQ);
    }).catch(e => {
      const box = body.querySelector('[data-full]');
      if (box) box.textContent = '全文加载失败: ' + e;
    });
  }

  // 环境速查详情：摘要全文+标签 pills+全文（full=1 懒加载，fillKnowledgeBody
  // 同构——重查列表按 entry_id 取行，真实端点与 mock 同契约）；tags 逗号拆
  // pills 与 head 徽章同源（pills 保持纯文本不 md 化，知识别名先例）。
  function fillEnvBody(body, r) {
    const tags = String(r.tags || '').split(',').map(s => s.trim()).filter(Boolean);
    body.innerHTML = kv('摘要', ZB.md(r.summary || ''), true) +
      '<div class="kv"><span class="k">标签</span><div class="pillrow">' +
      (tags.length
        ? tags.map(t => '<span class="pill cyan">' + ZB.mark(ZB.esc(t), lastQ) + '</span>').join('')
        : '<span class="muted">—</span>') + '</div></div>' +
      '<div class="kv"><span class="k">全文</span><div class="v md-body" data-full="1">加载中…</div></div>';
    ZB.markText(body, lastQ);
    ZB.api.get('/api/env?q=' + encodeURIComponent(lastQ) + '&full=1&limit=200').then(rr => {
      const box = body.querySelector('[data-full]');
      if (!box) return;
      const hit = ((rr.data && rr.data.results) || []).filter(x => x.entry_id === r.entry_id)[0];
      box.innerHTML = hit && hit.body ? ZB.md(hit.body) : '（全文不可用）';
      ZB.markText(box, lastQ);
    }).catch(e => {
      const box = body.querySelector('[data-full]');
      if (box) box.textContent = '全文加载失败: ' + e;
    });
  }

  // 头部模板：标题/副行一行截断（CSS ellipsis）+ 计数徽标 + 次要信息小字
  function headHTML(r) {
    if (col === 'review') {
      // knowledge 候选：标题/摘要为主文案+「知识」pill 标识（与 lesson 候选
      // 的青色证据链头区分）；无聚类计数与会话链，meta 只显域。
      if (r.kind === 'knowledge') {
        return '<div class="kb-item-main"><div class="kb-item-title">' +
          ZB.mark(ZB.esc(r.title || r.signature || ''), lastQ) + ' <span class="pill know">知识</span></div>' +
          '<div class="kb-item-sub">' + ZB.mark(ZB.esc(r.summary || ''), lastQ) + '</div></div>' +
          '<span class="kb-item-meta">' + ZB.esc(r.shard || r.suggested_shard || '未分类') + '</span>';
      }
      // v14 F2：head 文案中文化（「候选 #id · 分片 x」）+ 折叠态「忽略」小
      // 按钮（lesson 候选专属；knowledge 候选交互不动——已有内容不走忽略流）。
      return '<div class="kb-item-main"><div class="kb-item-title">候选 #' + ZB.esc(r.id) +
        ' · 分片 ' + ZB.esc(r.suggested_shard || 'general') + '</div>' +
        '<div class="kb-item-sub">' + ZB.mark(ZB.esc(r.representative || r.signature || ''), lastQ) + '</div></div>' +
        '<span class="pill cyan">×' + ZB.esc(r.count) + '</span>' +
        '<span class="kb-item-meta">会话 ' + ZB.esc(r.sessions_count) + ' 个</span>' +
        '<button class="cand-mini-btn" type="button" title="忽略该候选（不入库）">忽略</button>' +
        '<button class="cand-mini-btn cand-ignore-sig" type="button" title="同签名候选后续不再出现在待审列表，可在已忽略列表撤销">后续都忽略</button>';
    }
    if (col === 'lessons') {
      return '<div class="kb-item-main"><div class="kb-item-title">' + ZB.mark(ZB.esc(r.title), lastQ) + '</div></div>' +
        '<span class="pill cyan">命中 ' + ZB.esc(r.hit_count) + '</span>' +
        '<span class="kb-item-meta">' + ZB.esc(r.shard) + ' · ' + ZB.esc(r.date_raw || '') + '</span>';
    }
    if (col === 'env') {
      // 环境速查头：标题+摘要副行（CSS ellipsis）+tags 徽章（pill cyan）+
      // 命中数与最近命中日期（展示与服务端 hit_count 降序排序键一致）。
      const tags = String(r.tags || '').split(',').map(s => s.trim()).filter(Boolean);
      return '<div class="kb-item-main"><div class="kb-item-title">' + ZB.mark(ZB.esc(r.title), lastQ) + '</div>' +
        '<div class="kb-item-sub">' + ZB.mark(ZB.esc(r.summary || ''), lastQ) + '</div></div>' +
        tags.map(t => '<span class="pill cyan">' + ZB.mark(ZB.esc(t), lastQ) + '</span>').join('') +
        '<span class="kb-item-meta">命中 ' + ZB.esc(r.hit_count) +
        (r.last_hit ? ' · ' + ZB.esc(r.last_hit) : '') + '</span>';
    }
    return '<div class="kb-item-main"><div class="kb-item-title">' + ZB.mark(ZB.esc(r.title), lastQ) + '</div>' +
      '<div class="kb-item-sub">' + ZB.mark(ZB.esc(r.summary || ''), lastQ) + '</div></div>' +
      '<span class="kb-item-meta">' + ZB.esc(r.shard) + '</span>';
  }

  function makeItem(r) {
    const key = itemKey(r);
    const it = document.createElement('div');
    it.className = 'kb-item';
    it.dataset.key = key;
    const head = document.createElement('div');
    head.className = 'kb-item-head';
    head.innerHTML = headHTML(r) +
      '<button class="btn ghost sm kb-collapse" type="button" aria-label="收起">收起</button>';
    const body = document.createElement('div');
    body.className = 'kb-item-body';
    body.innerHTML = '<div class="skeleton" style="height:48px"></div>';
    head.addEventListener('click', ev => {
      if (ev.target.closest('button')) return; // 收起按钮走自己的 handler
      toggleItem(key, it);
    });
    head.querySelector('.kb-collapse').addEventListener('click', ev => {
      ev.stopPropagation(); // 防冒泡到 head 触发 toggle 重新展开
      if (openKey === key) { openKey = ''; it.classList.remove('open'); }
    });
    // v14 F2 折叠态「忽略」（lesson 候选 head 专属按钮）：click 先
    // stopPropagation 防点忽略误展开（head 的 button 守卫之外再加一道，
    // 红线双层）；成功走既有 dismiss 收敛路径（openKey 清空+load 重拉）。
    const miniBtn = head.querySelector('.cand-mini-btn');
    if (miniBtn) miniBtn.addEventListener('click', ev => {
      ev.stopPropagation();
      miniBtn.disabled = true;
      const label = miniBtn.textContent, tip = miniBtn.title; // 失败复原用初值快照，防与模板文案漂移
      // 失败可见反馈（reviewer P2-4：折叠态无 result 行，此前只静默复原）：
      // 文案短暂切「忽略失败」，1.5s 后复原可重试；title 同步，零新增 DOM。
      const fail = () => {
        miniBtn.textContent = '忽略失败';
        miniBtn.title = '忽略失败，可重试';
        setTimeout(() => {
          miniBtn.textContent = label;
          miniBtn.title = tip;
          miniBtn.disabled = false;
        }, 1500);
      };
      ZB.api.post('/api/candidates/' + r.id + '/dismiss', null).then(rr => {
        if (!rr.ok) { fail(); return; }
        openKey = '';
        refreshBadges();
        load();
      }).catch(fail);
    });
    // T3「后续都忽略」（签名级持久忽略，lesson 候选专属按钮）：影响面=同签名
    // 全部后续候选，两段式确认防误点（ZB.arm，IAB 无原生 confirm）；成功后
    // 待审列表收敛+notice 指路撤销入口（已忽略列表卡随 renderPage 一并重建）。
    // 失败反馈复用 mini-btn 同款「忽略失败」1.5s 复原通道。
    const sigBtn = head.querySelector('.cand-ignore-sig');
    if (sigBtn) sigBtn.addEventListener('click', ev => {
      ev.stopPropagation();
      if (!ZB.arm(sigBtn, '确认忽略？')) return;
      sigBtn.disabled = true;
      const label = sigBtn.textContent, tip = sigBtn.title; // 失败复原用初值快照
      const fail = () => {
        sigBtn.textContent = '忽略失败';
        sigBtn.title = '忽略失败，可重试';
        setTimeout(() => {
          sigBtn.textContent = label;
          sigBtn.title = tip;
          sigBtn.disabled = false;
        }, 1500);
      };
      ZB.api.post('/api/candidates/' + r.id + '/ignore', null).then(rr => {
        if (!rr.ok) { fail(); return; }
        openKey = '';
        notice = '已忽略该签名（同错误后续不再待审），可在「已忽略列表」撤销';
        refreshBadges();
        load();
      }).catch(fail);
    });
    it.appendChild(head);
    it.appendChild(body);
    if (openKey === key) { // 翻页回来时恢复该条展开态
      it.classList.add('open');
      fillBody(it);
    }
    return it;
  }

  function renderPage() {
    resultsEl.textContent = '';
    if (!allRows.length) {
      statusEl.textContent = (lastQ ? '未命中' : '该栏暂无数据') + (notice ? ' · ' + notice : '');
      resultsEl.innerHTML = '<div class="card"><div class="empty">' + emptySVG('search') +
        '<p>' + (lastQ
          ? '没有命中「' + ZB.esc(lastQ) + '」相关条目<br>换关键词试试（错误码 / 库名 / 中文短语 / 英文术语）'
          : '这一栏还没有数据<br>候选由 zb analyze 聚类产出；教训与方案由 zb add 写入') +
        '</p></div></div>';
      // T3：待审栏空态也保留已忽略列表入口（列表清空恰是撤销忽略的常见时机）。
      if (col === 'review') resultsEl.appendChild(makeIgnoredCard());
      return;
    }
    const PER_PAGE = ZB.getPageSize(); // 全局每页条数（pager 内可选 10/20，翻页时重读）
    const totalPages = Math.max(1, Math.ceil(allRows.length / PER_PAGE));
    const start = (page - 1) * PER_PAGE;
    statusEl.textContent = (lastQ
      ? '检索「' + ZB.esc(lastQ) + '」· 命中 ' + allRows.length + ' 条'
      : '浏览模式 · 共 ' + allRows.length + ' 条') +
      (totalPages > 1 ? ' · 第 ' + page + ' / ' + totalPages + ' 页' : '') +
      (notice ? ' · ' + notice : '');
    const wrap = document.createElement('div');
    allRows.slice(start, start + PER_PAGE).forEach(r => wrap.appendChild(makeItem(r)));
    resultsEl.appendChild(wrap);
    wrap.classList.remove('fade-in');
    void wrap.offsetWidth; // 重放淡入（reflow 重置动画）
    wrap.classList.add('fade-in');
    resultsEl.appendChild(ZB.makePager(page, totalPages, turn)); // 无条件挂载：单页轻量 pager 保留条数选择器入口
    // T3：review 栏 pager 之后常驻「已忽略列表」折叠卡（撤销忽略入口）。
    if (col === 'review') resultsEl.appendChild(makeIgnoredCard());
  }

  // 翻页：重渲染并滚到列表顶部（sticky topbar 84px + 余量；reduced-motion 即跳）
  function turn(p) {
    page = p;
    renderPage();
    const y = resultsEl.getBoundingClientRect().top + window.scrollY - 110;
    scrollToY(Math.max(0, y));
  }

  // —— T3 已忽略列表折叠卡（review 栏专用，renderPage pager 之后常驻）——
  // 展开态跨 load 重渲染记忆（ignoredOpen）：unignore 后保持展开直接看收敛
  // 结果，不必重新点开。复用 .kb-item 手风琴结构；head 点击双态翻转（独立卡
  // 不参与列表单开互斥）。取消忽略后两处刷新：本卡随 load 重拉 + 主列表同
  // 签名行立即回审（同一 load 覆盖，无需二次请求）。
  let ignoredOpen = false;
  function makeIgnoredCard() {
    const card = document.createElement('div');
    card.className = 'kb-item kb-ignored-card';
    card.id = 'ignoredlist';
    const head = document.createElement('div');
    head.className = 'kb-item-head';
    head.innerHTML = '<div class="kb-item-main"><div class="kb-item-title">已忽略列表' +
      '<span class="pill gray">候选 + 签名</span></div>' +
      '<div class="kb-item-sub">被忽略的候选与同签名候选均不进待审；候选可恢复待审，签名可取消忽略</div></div>' +
      '<span class="kb-item-meta">点击展开 / 收起</span>';
    const body = document.createElement('div');
    body.className = 'kb-item-body';
    head.addEventListener('click', () => {
      ignoredOpen = !card.classList.contains('open');
      card.classList.toggle('open', ignoredOpen);
      if (ignoredOpen && body.dataset.loaded !== '1') fillIgnoredBody(body);
    });
    if (ignoredOpen) {
      card.classList.add('open');
      fillIgnoredBody(body);
    }
    card.appendChild(head);
    card.appendChild(body);
    return card;
  }

  // v15 两段化：第一段「已忽略候选」=行级 dismissed（GET /api/candidates?status=dismissed，
  // 可恢复待审）；第二段「已忽略签名」=T3 名单（/api/candidates/ignored，内容与原实现一致）。
  // 两请求并行、一段失败只降级该段文案不拖垮另一段。
  // T-A 两段统一「搜索框+计数+pager+列表」：候选段补齐分页（原仅签名段有），
  // 搜索为前端 substring 即时过滤（数据全量在内存），输入变化翻回第 1 页、
  // 清空恢复全量；条数选择器走全局档位（ZB.getPageSize 渲染时重读）。
  function fillIgnoredBody(body) {
    body.dataset.loaded = '1';
    body.innerHTML = '<div class="skeleton" style="height:48px"></div>';
    const mutedDiv = t => {
      const el = document.createElement('div');
      el.className = 'muted';
      el.style.padding = '0.375rem 0.25rem';
      el.textContent = t;
      return el;
    };
    const secTitle = t => {
      const el = document.createElement('div');
      el.className = 'muted';
      el.style.cssText = 'font-weight:600;padding:0.5rem 0.25rem 0.125rem';
      el.textContent = t;
      return el;
    };
    Promise.all([
      ZB.api.get('/api/candidates?status=dismissed').catch(e => ({ err: e })),
      ZB.api.get('/api/candidates/ignored').catch(e => ({ err: e }))
    ]).then(([dRes, iRes]) => {
      // 失败清除已加载标记：收起再展开会重新拉取，留出原地重试路径（原实现语义；
      // ZB.api 对 HTTP 错误 resolve {ok:false,data:{error}}，仅网络异常 reject，两形态都要防）
      if (dRes.err || dRes.ok === false || iRes.err || iRes.ok === false) delete body.dataset.loaded;
      body.textContent = '';
      body.appendChild(mutedDiv('口径：候选=单次忽略（仅该行不进待审，可恢复待审）；' +
        '签名=后续都忽略（同签名全部候选不进待审，可撤销）'));
      // 段构造器：搜索框+计数+pager+列表（两段统一形态，样式复用 searchbar 组）。
      const attachSec = (host, allRows, textOf, rowOf, ph, emptyText) => {
        let q = '', pg = 1;
        const bar = document.createElement('div');
        bar.className = 'searchbar';
        bar.style.padding = '0.25rem';
        const wrap = document.createElement('div');
        wrap.className = 'searchwrap';
        wrap.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="11" cy="11" r="7"/><path d="M21 21l-4.35-4.35"/></svg>';
        const inp = document.createElement('input');
        inp.className = 'ignored-search';
        inp.type = 'search';
        inp.placeholder = ph;
        inp.addEventListener('input', () => { q = inp.value.trim().toLowerCase(); pg = 1; render(); });
        wrap.appendChild(inp);
        bar.appendChild(wrap);
        const cnt = document.createElement('div');
        cnt.className = 'muted';
        cnt.style.cssText = 'font-size:0.78125rem;padding:0.1875rem 0.25rem';
        const list = document.createElement('div');
        const render = () => {
          const rows = q ? allRows.filter(r => textOf(r).toLowerCase().indexOf(q) >= 0) : allRows;
          cnt.textContent = q ? '命中 ' + rows.length + ' 条（清空搜索框恢复全量）'
            : '共 ' + rows.length + ' 条';
          list.textContent = '';
          if (!rows.length) {
            list.appendChild(mutedDiv(q ? '无命中' : emptyText));
            return;
          }
          const per = ZB.getPageSize();
          const totalPages = Math.max(1, Math.ceil(rows.length / per));
          if (pg > totalPages) pg = totalPages;
          rows.slice((pg - 1) * per, pg * per).forEach(row => list.appendChild(rowOf(row)));
          list.appendChild(ZB.makePager(pg, totalPages, p => { // 无条件挂载：单页轻量 pager 保留条数选择器入口
            pg = p;
            render();
          }));
        };
        render();
        host.appendChild(bar);
        host.appendChild(cnt);
        host.appendChild(list);
      };
      // 第一段：已忽略候选（行级 dismissed，单次忽略）。搜索字段与主列表
      // candText 同源（标题/摘要/签名等全字段）。
      body.appendChild(secTitle('已忽略候选（单次忽略）'));
      if (dRes.err || dRes.ok === false) {
        body.appendChild(mutedDiv('已忽略候选加载失败: ' +
          ZB.esc(dRes.err ? String(dRes.err.message || dRes.err) : (dRes.data && dRes.data.error) || '请求失败')));
      } else {
        attachSec(body, (dRes.data && dRes.data.candidates) || [], candText, makeDismissedRow,
          '搜已忽略候选（标题/摘要/签名）',
          '暂无被忽略的候选（待审列表条目上「忽略」入口加入，可在下方恢复待审）');
      }
      // 第二段：已忽略签名（后续都忽略，T3 名单）。
      body.appendChild(secTitle('已忽略签名（后续都忽略）'));
      if (iRes.err || iRes.ok === false) {
        body.appendChild(mutedDiv('忽略名单加载失败: ' +
          ZB.esc(iRes.err ? String(iRes.err.message || iRes.err) : (iRes.data && iRes.data.error) || '请求失败')));
        return;
      }
      attachSec(body, (iRes.data && iRes.data.ignored) || [],
        r => (r.signature || '') + '\n' + (r.note || ''), makeIgnoredRow,
        '搜已忽略签名（签名/备注）',
        '暂无忽略的签名（待审列表条目上「后续都忽略」入口加入）');
    });
  }

  // makeDismissedRow 是「已忽略候选」段一行（行级 dismissed）：标题/摘要/时间
  // +「恢复待审」「后续都忽略」两按钮。按 status 防御——promoted/rejected 终态
  // 行不出按钮（后端 409 守卫已有，前端禁显双保险）。「后续都忽略」=二级忽略
  // 入口（T-A）：行级升级签名级，confirm 防误点（影响面=同签名全部后续候选，
  // 与待审行 cand-ignore-sig 同文案风格）；成功后 ignoredOpen 保持展开+load()
  // 整体重拉——后端 listVisibleCandidates 对任意 status 过滤签名已忽略行，
  // 该行自动从 dismissed 段消失、进签名段，前端零过滤代码。失败反馈复用
  // 「忽略失败」1.5s 复原通道（makeItem L1200 同款）。
  function makeDismissedRow(row) {
    const el = document.createElement('div');
    el.className = 'ignored-row';
    const main = document.createElement('div');
    main.className = 'ignored-row-main';
    const title = row.title || row.representative || row.signature || ('候选 #' + row.id);
    const summary = row.summary || '';
    main.innerHTML = '<div style="font-weight:600">' + ZB.esc(title) + '</div>' +
      (summary ? '<div class="muted" style="font-size:0.78125rem;margin-top:0.1875rem">' + ZB.esc(summary) + '</div>' : '') +
      '<div class="muted" style="font-size:0.78125rem;margin-top:0.1875rem">忽略于 ' +
      ZB.esc(String(row.created || '').slice(0, 10) || '—') +
      (row.count ? ' · 出现 ' + ZB.esc(row.count) + ' 次' : '') +
      ' · 候选 #' + ZB.esc(row.id) + '</div>';
    el.appendChild(main);
    if (row.status !== 'dismissed') return el; // 终态行只读展示（防御，正常不出现）
    const btn = document.createElement('button');
    btn.className = 'btn ghost sm';
    btn.type = 'button';
    btn.textContent = '恢复待审';
    btn.addEventListener('click', () => {
      btn.disabled = true;
      ZB.api.post('/api/candidates/' + row.id + '/undismiss', null).then(rr => {
        if (!rr.ok) { btn.disabled = false; return; }
        ignoredOpen = true; // 保持展开看收敛结果；load 重拉两段+主列表（回审）
        load();
      }).catch(() => { btn.disabled = false; });
    });
    el.appendChild(btn);
    const sigBtn = document.createElement('button');
    sigBtn.className = 'btn ghost sm dismissed-ignore-sig';
    sigBtn.type = 'button';
    sigBtn.title = '同签名候选（含本行）后续都不再出现在待审列表，可在「已忽略签名」撤销';
    sigBtn.textContent = '后续都忽略';
    sigBtn.addEventListener('click', () => {
      if (!ZB.arm(sigBtn, '确认忽略？')) return;
      sigBtn.disabled = true;
      const label = sigBtn.textContent, tip = sigBtn.title; // 失败复原用初值快照
      const fail = () => {
        sigBtn.textContent = '忽略失败';
        sigBtn.title = '忽略失败，可重试';
        setTimeout(() => {
          sigBtn.textContent = label;
          sigBtn.title = tip;
          sigBtn.disabled = false;
        }, 1500);
      };
      ZB.api.post('/api/candidates/' + row.id + '/ignore', null).then(rr => {
        if (!rr.ok) { fail(); return; }
        notice = '已忽略该签名（同错误后续不再待审），可在「已忽略列表→已忽略签名」撤销';
        ignoredOpen = true; // 保持展开看收敛结果；load 重拉两段+主列表（行自动跨段收敛）
        load();
      }).catch(fail);
    });
    el.appendChild(sigBtn);
    return el;
  }

  function makeIgnoredRow(row) {
    const el = document.createElement('div');
    el.className = 'ignored-row';
    const main = document.createElement('div');
    main.className = 'ignored-row-main';
    main.innerHTML = '<div class="ignored-sig mono">' + ZB.esc(row.signature) + '</div>' +
      '<div class="muted" style="font-size:0.78125rem;margin-top:0.1875rem">加入于 ' +
      ZB.esc(String(row.created || '').slice(0, 10) || '—') +
      (row.note ? ' · ' + ZB.esc(row.note) : '') +
      ' · 当前待审 ' + ZB.esc(row.candidates || 0) + ' 条</div>';
    const btn = document.createElement('button');
    btn.className = 'btn ghost sm';
    btn.type = 'button';
    btn.textContent = '取消忽略';
    if (!row.id) {
      btn.disabled = true;
      btn.title = '该签名已无候选行，无法按 id 撤销';
    } else {
      btn.addEventListener('click', () => {
        btn.disabled = true;
        ZB.api.post('/api/candidates/' + row.id + '/unignore', null).then(rr => {
          if (!rr.ok) { btn.disabled = false; return; }
          ignoredOpen = true; // 保持展开看收敛结果；load 重拉名单+主列表（回审）
          load();
        }).catch(() => { btn.disabled = false; });
      });
    }
    el.appendChild(main);
    el.appendChild(btn);
    return el;
  }

  // 四栏条数徽标（/api/stats：lessons/knowledge/env 全库数、candidates 待审数）。
  // 提函数供提交/采纳/拒绝后即时刷新（数据变更闭环反馈；失败静默保持旧值）。
  function refreshBadges() {
    ZB.api.get('/api/stats').then(r => {
      if (!r.ok) return;
      document.getElementById('cnt-lessons').textContent = ZB.fmt.num(r.data.lessons || 0);
      document.getElementById('cnt-knowledge').textContent = ZB.fmt.num(r.data.knowledge || 0);
      document.getElementById('cnt-review').textContent = ZB.fmt.num(r.data.candidates || 0);
      document.getElementById('cnt-env').textContent = ZB.fmt.num(r.data.env || 0);
    }).catch(() => { /* 徽标保持 skeleton */ });
  }
  refreshBadges();

  // —— 候选详情（v2 功能全量迁移）：证据 + 入库表单（promote）/ 忽略（dismiss），
  //    写接口经 ZB.api.post 自动带 X-ZB-Token。 ——
  function todayISO() {
    const d = new Date();
    return d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0');
  }

  // —— 知识入库通道（T3）——
  // 提交前轻校验：后端校验器为准（fail-closed），此层只为省一轮 400 往返，
  // 规则同源镜像计划文件决策 3：title/aliases/summary 非空；body ≥200 字且
  // 含代码围栏或「## 」小节（保证「说明+示例」结构）。
  function validateKnowDraft(p) {
    const missing = [];
    if (!p.title) missing.push('标题');
    if (!p.aliases) missing.push('别名');
    if (!p.summary) missing.push('一句话摘要');
    if (missing.length) return missing.join('/') + ' 必填';
    const body = String(p.body || '');
    // code point 计数对齐 Go rune（UTF-16 length 把代理对算 2，中文正文无
    // 差、emoji 正文会虚高——与后端 utf8.RuneCountInString 同口径镜像）。
    const chars = Array.from(body).length;
    if (chars < 200) return '正文不足 200 字（当前 ' + chars + '）：须含适用条件/验证证据/结论/坑的详细说明与示例';
    // 行首 ## 判定对齐 Go 逐行 HasPrefix（indexOf 会放过句中 "## " 子串）。
    if (body.indexOf('```') < 0 && !/^##\s/m.test(body)) {
      return '正文须含代码围栏（```）或至少一个「## 」小节标题（保证说明+示例结构）';
    }
    return '';
  }

  // 新增知识表单（modal）：双按钮=提交待审（缺省，mode=approve）/直接入库
  // （mode=auto）；400/409 弹窗不关、错误置顶；成功关弹窗+notice 回执，
  // 数据落点栏自动刷新（added→本栏 load，pending→待审栏徽标）。
  function openKnowForm() {
    const shardOpts = KNOW_SHARDS.map(s =>
      '<option value="' + s + (s === '未分类' ? '" selected' : '"') + '>' + s + '</option>').join('');
    const bodyEl = ZB.modal.open('新增知识',
      '<div class="cand-form know-form">' +
      '<div class="kf-err" style="display:none"></div>' +
      '<label>标题<input class="kf-title" type="text" placeholder="如：Go 386 平台 64 位原子字段对齐"></label>' +
      '<label>知识域<select class="kf-shard">' + shardOpts + '</select></label>' +
      '<label>别名（逗号分隔，供检索命中）<input class="kf-aliases" type="text" placeholder="英文术语, 中文口语词, 缩写变体"></label>' +
      '<label>一句话摘要<input class="kf-summary" type="text" placeholder="一句话讲清这条方案解决什么问题"></label>' +
      '<label>正文（markdown）<textarea class="kf-body" rows="7"></textarea>' +
      '<div class="kf-note muted" title="建议四节：适用条件（平台/环境/版本约束，不满足则不适用）/ 验证环境与证据（命令+关键输出 ≤3 行，无证据不入库）/ 结论与步骤 / 坑与修复（现象→根因→正确模式）">正文 ≥200 字且含代码围栏（```）或「## 」小节；四节结构模板见输入框内示例</div></label>' +
      '<div class="cand-actions"><button class="btn kf-approve" type="button">提交待审</button>' +
      '<button class="btn ghost kf-auto" type="button">直接入库</button>' +
      '<span class="muted result" style="font-size:0.78125rem"></span></div></div>');
    // v14 F3 一屏化：placeholder 收成 2 段精简示例（完整四节规范挪 kf-note
    // 的 title 提示；multiline placeholder 经属性赋值渲染换行）
    bodyEl.querySelector('.kf-body').placeholder =
      '## 适用条件\n<目标平台 / 环境 / 版本约束；不满足则本条不适用>\n\n' +
      '## 结论 / 步骤\n1. <可执行步骤；另补「验证环境与证据」「坑与修复」两节>';
    const errEl = bodyEl.querySelector('.kf-err');
    const resultEl = bodyEl.querySelector('.result');
    const submit = mode => {
      const payload = {
        title: bodyEl.querySelector('.kf-title').value.trim(),
        shard: bodyEl.querySelector('.kf-shard').value,
        aliases: bodyEl.querySelector('.kf-aliases').value.trim(),
        summary: bodyEl.querySelector('.kf-summary').value.trim(),
        body: bodyEl.querySelector('.kf-body').value,
        mode: mode
      };
      const err = validateKnowDraft(payload);
      if (err) { resultEl.textContent = ''; errEl.style.display = ''; errEl.textContent = err; return; }
      errEl.style.display = 'none';
      resultEl.textContent = mode === 'auto' ? '入库中…' : '提交中…';
      ZB.api.post('/api/knowledge/submit', payload).then(r => {
        if (!r.ok) { // 400 缺项/409 冲突：弹窗不关，错误置顶供补全重提
          resultEl.textContent = '';
          errEl.style.display = '';
          errEl.textContent = '失败(' + r.code + '): ' + (r.data && r.data.error ? r.data.error : '请求失败');
          return;
        }
        ZB.modal.close();
        if (r.data.op === 'added') {
          notice = '已直接入库' + (r.data.entry_id ? '（' + r.data.entry_id + '）' : '') + '：见「知识库方案」栏';
          if (col === 'knowledge') { page = 1; load(); } else refreshBadges();
        } else {
          notice = '已提交待审（候选 #' + (r.data.candidate_id != null ? r.data.candidate_id : '?') + '）：见「待审核入库」栏';
          if (col === 'review') load(); else refreshBadges();
        }
      }).catch(e => {
        resultEl.textContent = '';
        errEl.style.display = '';
        errEl.textContent = '请求失败: ' + e;
      });
    };
    bodyEl.querySelector('.kf-approve').addEventListener('click', () => submit('approve'));
    bodyEl.querySelector('.kf-auto').addEventListener('click', () => submit('auto'));
  }

  function fillCandidateBody(body, c) {
    body.innerHTML = '<div class="skeleton" style="height:60px"></div>';
    ZB.api.get('/api/candidates/' + c.id).then(r => {
      if (!r.ok) { body.innerHTML = '<div class="muted">详情加载失败: ' + ZB.esc(r.data && r.data.error) + '</div>'; return; }
      // 详情形状归一：真实后端包裹 {candidate:{...,draft:{...}}}，mock 扁平。
      // draft 字段上翻合并后两态同形（lesson 的 sessions / knowledge 的
      // title/body 等表单字段同源可读）。
      const d = r.data.candidate
        ? Object.assign({}, r.data.candidate, r.data.candidate.draft || {})
        : r.data;
      if ((d.kind || c.kind) === 'knowledge') { fillKnowledgeCandBody(body, c, d); return; }
      const sessions = d.sessions || [];
      const suggest = SHARDS.indexOf(d.suggested_shard) >= 0 ? d.suggested_shard : 'general';
      const shardOpts = SHARDS.map(s =>
        '<option value="' + s + (s === suggest ? '" selected' : '"') + '>' + s + '</option>').join('');
      body.innerHTML =
        kv('代表证据', ZB.mark(ZB.esc(d.representative || c.representative || ''), lastQ)) +
        '<div class="muted mono" style="font-size:0.75rem;word-break:break-all;margin-top:8px">签名: ' + ZB.esc(d.signature || c.signature) + '</div>' +
        '<div style="margin-top:8px;font-size:0.78125rem" class="muted">涉及会话（' + ZB.esc(sessions.length) + '）：</div>' +
        '<div class="cand-sess"></div>' + // 会话 pill 行分页容器（翻页只重建本容器，表单不重渲）
        '<div class="cand-form">' +
        '<label>分片（promote 目标 lessons 分片）<select class="f-shard">' + shardOpts + '</select></label>' +
        '<label>摘要<input class="f-summary" type="text" placeholder="一句话教训"></label>' +
        '<label>根因<textarea class="f-root" rows="2" placeholder="根因（关键词）"></textarea></label>' +
        '<label>正确模式<textarea class="f-fix" rows="2" placeholder="怎么避坑/修复"></textarea></label>' +
        '<label>日期<input class="f-date" type="date" value="' + todayISO() + '"></label>' +
        '<div class="cand-actions"><button class="btn ghost draft" type="button">✦ AI 起草</button>' +
        '<button class="btn promote" type="button">入库</button>' +
        '<button class="btn ghost dismiss" type="button">忽略</button>' +
        '<span class="muted result" style="font-size:0.78125rem"></span></div></div>';
      // 会话 pill 行分页：候选可聚数百会话，全量 pill 行撑爆手风琴；条数
      // 取全局设置（与列表 pager 一致），翻页只重建 .cand-sess 容器。
      const sessBox = body.querySelector('.cand-sess');
      let sessPage = 1;
      const renderSess = () => {
        const per = ZB.getPageSize();
        const totalPages = Math.max(1, Math.ceil(sessions.length / per));
        if (sessPage > totalPages) sessPage = totalPages;
        sessBox.textContent = '';
        const row = document.createElement('div');
        row.className = 'pillrow';
        row.innerHTML = sessions.slice((sessPage - 1) * per, sessPage * per)
          .map(s => '<span class="pill gray">' + ZB.esc(s) + '</span>').join('') || '<span class="muted">—</span>';
        sessBox.appendChild(row);
        sessBox.appendChild(ZB.makePager(sessPage, totalPages, p => { // 无条件挂载：单页轻量 pager 保留条数选择器入口
          sessPage = p;
          renderSess();
          const y = sessBox.getBoundingClientRect().top + window.scrollY - 110;
          scrollToY(Math.max(0, y));
        }));
      };
      renderSess();
      const resultEl = body.querySelector('.result');
      // v14 F2 入库引导：摘要/根因/正确模式任一空 → disabled+title 指路
      // （AI 起草或手填后 input 事件实时解锁）。引导≠放松校验：promote 点击
      // 态必填检查与 store 层校验原样保留（双层防线不撤）。
      const sumEl = body.querySelector('.f-summary');
      const rootEl = body.querySelector('.f-root');
      const fixEl = body.querySelector('.f-fix');
      const promoteBtn = body.querySelector('.promote');
      const updPromoteState = () => {
        const empty = !sumEl.value.trim() || !rootEl.value.trim() || !fixEl.value.trim();
        promoteBtn.disabled = empty;
        promoteBtn.title = empty ? '请先 AI 起草或手填方案' : '';
      };
      [sumEl, rootEl, fixEl].forEach(el => el.addEventListener('input', updPromoteState));
      updPromoteState();
      // lessons_submit 提交材料预填：draft.summary/root_cause/fix 非空=
      // 提交方已写好的材料（lessons_submit 通道持久化），人审直接微调
      // 入库；analyze 聚类候选无这些字段，保持空表单+AI 起草原行为。
      // 预填仅在表单全空时发生（人已手填不抢；与 AI 起草的 confirm 守卫同精神）。
      if ((d.root_cause || d.fix) && !sumEl.value && !rootEl.value && !fixEl.value) {
        sumEl.value = d.summary || d.representative || '';
        rootEl.value = d.root_cause || '';
        fixEl.value = d.fix || '';
        updPromoteState();
      }
      // v14 F2「✦ AI 起草」：POST draft → 三字段回填。覆盖已有内容前
      // 两段式确认（ZB.arm）；loading 态按钮禁用+文案切换；失败走本卡
      // result 行提示（全站无全局 toast 机制，dismiss/promote 失败提示同款通道）。
      const draftBtn = body.querySelector('.draft');
      draftBtn.addEventListener('click', () => {
        if ((sumEl.value.trim() || rootEl.value.trim() || fixEl.value.trim()) &&
          !ZB.arm(draftBtn, '覆盖,确认?')) return;
        draftBtn.disabled = true;
        draftBtn.textContent = '起草中…';
        resultEl.textContent = '';
        ZB.api.post('/api/candidates/' + c.id + '/draft', null).then(r2 => {
          draftBtn.disabled = false;
          draftBtn.textContent = '✦ AI 起草';
          if (!r2.ok) {
            resultEl.textContent = '起草失败(' + r2.code + '): ' + (r2.data && r2.data.error ? r2.data.error : '请求失败');
            return;
          }
          sumEl.value = r2.data.summary || '';
          rootEl.value = r2.data.root_cause || '';
          fixEl.value = r2.data.fix || '';
          resultEl.textContent = '已填入 AI 草稿，可微调后入库';
          updPromoteState();
        }).catch(e => {
          draftBtn.disabled = false;
          draftBtn.textContent = '✦ AI 起草';
          resultEl.textContent = '请求失败: ' + e;
        });
      });
      body.querySelector('.dismiss').addEventListener('click', () => {
        resultEl.textContent = '处理中…';
        ZB.api.post('/api/candidates/' + c.id + '/dismiss', null).then(r2 => {
          if (!r2.ok) { resultEl.textContent = '失败(' + r2.code + '): ' + (r2.data && r2.data.error); return; }
          openKey = '';
          refreshBadges();
          load(); // 列表收敛后页码由 settle 自动校正
        }).catch(e => { resultEl.textContent = '请求失败: ' + e; });
      });
      body.querySelector('.promote').addEventListener('click', () => {
        const payload = {
          shard: body.querySelector('.f-shard').value,
          summary: body.querySelector('.f-summary').value.trim(),
          root_cause: body.querySelector('.f-root').value.trim(),
          fix: body.querySelector('.f-fix').value.trim(),
          date: body.querySelector('.f-date').value
        };
        if (!payload.summary || !payload.root_cause || !payload.fix) {
          resultEl.textContent = '摘要/根因/正确模式三者必填';
          return;
        }
        resultEl.textContent = '入库中…';
        ZB.api.post('/api/candidates/' + c.id + '/promote', payload).then(r2 => {
          if (!r2.ok) {
            resultEl.textContent = '失败(' + r2.code + '): ' + (r2.data && r2.data.error ? r2.data.error : '请求失败');
            return;
          }
          resultEl.textContent = '已入库 编号 ' + (r2.data.entry && r2.data.entry.ref ? r2.data.entry.ref : '?');
          openKey = '';
          // POST 返回即写已落库（WAL 同进程直查），直接刷新；延迟可见期
          // 已被列表收敛取代（与 dismiss 同款）。徽标同步防三栏计数滞留。
          refreshBadges();
          load();
        }).catch(e => { resultEl.textContent = '请求失败: ' + e; });
      });
    }).catch(e => { body.innerHTML = '<div class="muted">详情加载失败: ' + ZB.esc(String(e)) + '</div>'; });
  }

  // 知识候选详情（kind=knowledge）：字段展示+可编辑采纳表单（字段同新增知识
  // 表单，draft 原值预填）；采纳走 /api/knowledge/approve（编辑值生效），
  // 拒绝复用既有 /api/candidates/{id}/dismiss。成功后 notice 回执随重渲染存活。
  function fillKnowledgeCandBody(body, c, d) {
    const shard = KNOW_SHARDS.indexOf(d.shard) >= 0 ? d.shard : '未分类';
    const shardOpts = KNOW_SHARDS.map(s =>
      '<option value="' + s + (s === shard ? '" selected' : '"') + '>' + s + '</option>').join('');
    const aliases = String(d.aliases || '').split(',').map(s => s.trim()).filter(Boolean);
    // draft.body 的 md 渲染预览：textarea 保留原文供编辑，预览供入库前核对
    const draftBody = String(d.body || '');
    body.innerHTML =
      kv('一句话摘要', ZB.mark(ZB.esc(d.summary || ''), lastQ)) +
      (draftBody ? kv('正文预览', ZB.md(draftBody), true) : '') +
      '<div class="kv"><span class="k">别名</span><div class="pillrow">' +
      (aliases.length
        ? aliases.map(a => '<span class="pill gray">' + ZB.mark(ZB.esc(a), lastQ) + '</span>').join('')
        : '<span class="muted">—</span>') + '</div></div>' +
      '<div class="muted" style="margin-top:8px;font-size:0.78125rem">提交于 ' +
      ZB.esc(String(d.created || '').slice(0, 10) || '—') + ' · 采纳入库前可编辑字段</div>' +
      '<div class="cand-form know-form">' +
      '<div class="kf-err" style="display:none"></div>' +
      '<label>标题<input class="kf-title" type="text" value="' + ZB.esc(d.title || '') + '"></label>' +
      '<label>知识域<select class="kf-shard">' + shardOpts + '</select></label>' +
      '<label>别名（逗号分隔）<input class="kf-aliases" type="text" value="' + ZB.esc(d.aliases || '') + '"></label>' +
      '<label>一句话摘要<input class="kf-summary" type="text" value="' + ZB.esc(d.summary || '') + '"></label>' +
      '<label>正文（markdown）<textarea class="kf-body" rows="8">' + ZB.esc(d.body || '') + '</textarea></label>' +
      '<div class="cand-actions"><button class="btn promote" type="button">采纳入库</button>' +
      '<button class="btn ghost dismiss" type="button">拒绝</button>' +
      '<span class="muted result" style="font-size:0.78125rem"></span></div></div>';
    ZB.markText(body.querySelector('.md-body'), lastQ); // 只高亮渲染预览区（表单文本不动）
    const errEl = body.querySelector('.kf-err');
    const resultEl = body.querySelector('.result');
    body.querySelector('.dismiss').addEventListener('click', () => {
      resultEl.textContent = '处理中…';
      ZB.api.post('/api/candidates/' + c.id + '/dismiss', null).then(r2 => {
        if (!r2.ok) { resultEl.textContent = '失败(' + r2.code + '): ' + (r2.data && r2.data.error); return; }
        notice = '已拒绝知识候选 #' + c.id;
        openKey = '';
        load(); // 列表收敛后页码由 settle 自动校正
      }).catch(e => { resultEl.textContent = '请求失败: ' + e; });
    });
    body.querySelector('.promote').addEventListener('click', () => {
      const payload = {
        id: c.id,
        title: body.querySelector('.kf-title').value.trim(),
        shard: body.querySelector('.kf-shard').value,
        aliases: body.querySelector('.kf-aliases').value.trim(),
        summary: body.querySelector('.kf-summary').value.trim(),
        body: body.querySelector('.kf-body').value
      };
      const err = validateKnowDraft(payload);
      if (err) { errEl.style.display = ''; errEl.textContent = err; return; }
      errEl.style.display = 'none';
      resultEl.textContent = '入库中…';
      ZB.api.post('/api/knowledge/approve', payload).then(r2 => {
        if (!r2.ok) {
          errEl.style.display = '';
          errEl.textContent = '失败(' + r2.code + '): ' + (r2.data && r2.data.error ? r2.data.error : '请求失败');
          return;
        }
        // 响应形态兼容：计划契约为顶层 entry_id，Go 实现（knowledge_submit.go）
        // 嵌套在 entry.entry_id——两形态都收，联调零改。
        const eid = r2.data.entry_id || (r2.data.entry && r2.data.entry.entry_id) || '';
        notice = '已采纳入库' + (eid ? ' ' + eid : '') + '：见「知识库方案」栏';
        resultEl.textContent = '已入库 ' + eid;
        openKey = '';
        refreshBadges();
        setTimeout(load, 800); // 给「已入库」留 0.8s 可见期（promote 同款）
      }).catch(e => { resultEl.textContent = '请求失败: ' + e; });
    });
  }

  load(); // 初始即当前栏浏览模式（q 空可浏览）
};

// ------------------------- usage（用量） -------------------------
pages.usage = function () {
  const contentEl = document.getElementById('content');
  const rangeEl = document.getElementById('rangebtns');
  let days = 'all'; // v14 反馈 5：缺省档「全部」（'1' | '7' | '30' | 'all'；API 已支持 days=N|all）
  let chartView = 'day'; // 合并图表卡双 tab：'day' 按日 | 'model' 按模型
  let lastVM = null;     // 双 tab 切换不重拉：缓存最近一次视图模型就地重渲染
  ZB.bindPillClicks(contentEl); // 防御：content 内若渲染可点会话徽标（历史 top 会话卡 v3 已挪、v7 并入 /sessions 会话统计卡）

  // —— 数据→视图模型（纯函数；渲染零聚合逻辑）——
  // v13 spark（T4）：卡语义对应的日序列（dayList 字段投影），statCard/
  // costCard 模板据此追加静态 sparkline；序列 <2 或全 0 由 sparkHTML 拦下。
  function statVM(label, value, extra, spark) {
    return { label, value: Number(value) || 0, extra: extra || '', spark: spark || null };
  }
  function usageVM(data) {
    const t = data.totals || {};
    const dayList = data.days || [];
    // v13 sparkline 日序列投影（T4）：按卡语义取 dayList 字段；会话数卡无日
    // 字段（days 契约只有 totals.sessions）不附 spark，长度/全 0 由 sparkHTML 兜底。
    const daySeq = f => dayList.map(d => Number(f(d)) || 0);
    // —— 模型分段序列（按日视图）：v3 真数据优先——days[].models（后端
    //    日×模型矩阵）存在且有效时按真实分布分段；否则回退窗口占比推算
    //    （兼容旧快照；分段和恒等于当日输入，正交不变量两路都保持）。
    //    模型色 --chart-1..6（theme.css c1..c6），第 7 个起并入「其他」灰。
    const models = (data.models || []).slice().sort((a, b) => (b.in + b.out) - (a.in + a.out));
    const dayReal = dayList.some(d => Array.isArray(d.models) && d.models.length &&
      d.models.reduce(function (a, m) { return a + (Number(m.in) || 0); }, 0) > 0);
    let shareBase = 0;
    for (const m of models) shareBase += Math.max(0, Number(m.in) || 0);
    const legend = []; // [{name, cls, share}]，share 和恒为 1（其他=余量）
    if (shareBase > 0) {
      let used = 0;
      models.filter(m => (Number(m.in) || 0) > 0).slice(0, 6).forEach((m, i) => {
        const share = m.in / shareBase;
        used += share;
        legend.push({ name: m.model, cls: 'c' + (i + 1), share });
      });
      if (1 - used > 1e-9) legend.push({ name: '其他', cls: 'cother', share: 1 - used });
    }
    // —— 按日堆叠柱数据（渲染层=ECharts，见 dayOption）：每日一根柱 =
    //    当日输入（main_in+sub_in，含缓存读，口径与 API 一致），柱内按
    //    模型分段。VM 只出数值段（name+v），百分比高度/tooltip HTML 由
    //    渲染层（option 构造）负责——渲染零聚合、渲染不回改数据的分工不变。
    const cols = dayList.map(d => {
      const inT = (Number(d.main_in) || 0) + (Number(d.sub_in) || 0);
      const outT = (Number(d.main_out) || 0) + (Number(d.sub_out) || 0);
      let segs;
      const dayMods = Array.isArray(d.models) ? d.models.filter(m => (Number(m.in) || 0) > 0) : [];
      if (dayReal && dayMods.length) {
        // 真矩阵路径：d.models 后端已按 in 降序；前 6 模型逐名成段，第 7+
        // 合并「其他」余量段。正交断言：Σ分段 == 当日输入（矩阵 SUM(tok_in)
        // 按日 = main_in+sub_in）——dayOption 据此对齐 series 再自检一次。
        const top = dayMods.slice(0, 6);
        const restIn = dayMods.slice(6).reduce((a, m) => a + (Number(m.in) || 0), 0);
        let segSum = 0;
        segs = top.map(m => {
          const v = Number(m.in) || 0; segSum += v;
          return { name: m.model, v };
        });
        if (restIn > 0) segs.push({ name: '其他', v: restIn });
        console.assert(Math.abs(segSum + restIn - inT) < 1,
          '按日分段非正交', d.date, segSum + restIn, inT);
      } else if (legend.length) {
        // 回退路径（旧快照无矩阵）：窗口占比推算（分段和恒等于当日输入，
        // 正交不变量两路都保持）。
        segs = legend.map(g => ({ name: g.name, v: inT * g.share }));
      } else { // 无模型数据兜底：整柱单段（青）
        segs = [{ name: '输入', v: inT }];
      }
      return {
        date: d.date, inT, outT,
        cacheRead: Number(d.cache_read) || 0, phantom: d.phantom || 0, segs
      };
    });
    // —— 单日峰值（v17 用户增量需求）：口径与按日图表柱高同源——直接复用
    //    cols 的 inT（当日输入合计=Σ模型 in，含缓存读；正交锚点同 dayOption
    //    渲染层自检），禁新造口径。share 分母 winInSum=窗口 ΣinT（同口径）。
    //    并列峰值取更近日（cols 日期升序，>= 使后者覆盖）；全 0 窗口
    //    peakDay=null（卡显「暂无数据」，不臆造 0 峰值）。不变量：peakDay
    //    非空 ⇒ winInSum ≥ peakDay.inT > 0（占比分母恒正，无需再设防）。
    let peakDay = null, winInSum = 0;
    for (const c of cols) {
      winInSum += c.inT;
      if (c.inT > 0 && (!peakDay || c.inT >= peakDay.inT)) peakDay = c;
    }
    // —— 按模型视图（v12 三段堆叠柱，渲染层=ECharts）：窗口模型聚合按总
    //    in 降序定柱序（colorOrder）。三段数据在 VM 层从日×模型矩阵逐日
    //    聚合（渲染零聚合分工不变）：cacheRead=Σ日 min(cache_read,in)
    //    （逐日钳制，与按日视图 tip 同口径，防旧快照 cache>in 失真）、
    //    nonCache=Σ日 (in−min) 恒≥0、out=Σ日 out。正交不变量：
    //    nonCache+cacheRead==Σ日矩阵 in（mIn，渲染层自检参照）；in=窗口
    //    聚合 in（柱序来源；与 mIn 同源，正常数据下相等）。
    const mAgg = {}; // model → {in,out,cacheRead,nonCache}（日×模型矩阵逐日聚合）
    dayList.forEach(d => (Array.isArray(d.models) ? d.models : []).forEach(m => {
      const a = mAgg[m.model] || (mAgg[m.model] = { in: 0, out: 0, cacheRead: 0, nonCache: 0 });
      const inN = Number(m.in) || 0;
      const c = Math.min(Number(m.cache_read) || 0, inN);
      a.in += inN; a.out += Number(m.out) || 0;
      a.cacheRead += c; a.nonCache += inN - c;
    }));
    const colorOrder = models.slice()
      .sort((a, b) => (Number(b.in) || 0) - (Number(a.in) || 0));
    const modelRows = colorOrder.map((m, i) => {
      const a = mAgg[m.model] || { in: 0, out: 0, cacheRead: 0, nonCache: 0 };
      // VM 层正交守卫（数学恒真，防未来改聚合公式时引入非正交）
      console.assert(Math.abs(a.nonCache + a.cacheRead - a.in) < 1,
        '按模型聚合非正交', m.model, a.nonCache + a.cacheRead, a.in);
      return {
        model: m.model, in: Number(m.in) || 0, cls: i < 6 ? 'c' + (i + 1) : 'cother',
        mIn: a.in, out: a.out, cacheRead: a.cacheRead, nonCache: a.nonCache
      };
    });
    // v4.5 成本节：window_usd 非数值（旧 mock/异常响应/字段缺失）视同无
    // cost——成本卡整卡不渲染（不臆造 0 成本）。
    const cost = data && data.cost && typeof data.cost.window_usd === 'number'
      ? data.cost : null;
    // v6 缓存占比（用户反馈：数字太大难心算）：口径锁死 SUM/SUM =
    // cache_read/(main_in+sub_in)。input 已含 cache_read（会话口径不变量，
    // 与 perfquery.go 缓存命中率同式）；分母 0 → 0（pct 出 0.0%）。
    const inTotal = (Number(t.main_in) || 0) + (Number(t.sub_in) || 0);
    const cacheRatio = inTotal > 0 ? (Number(t.cache_read) || 0) / inTotal : 0;
    // v18 闲时/非闲时双面板：API 两节齐备才渲染（后端 fail-open——zcodeDB
    // 未配置/tasks-index 查询失败时整节省略）。卡组与总量同款 statVM；缓存
    // 读占比分母=该面板输入合计（in 已含 cache_read 口径不变量），分母 0
    // 不显后缀；闲时面板多一张「任务数」。
    const opData = data.off_peak, nopData = data.non_off_peak;
    const offStats = d => [
      statVM('输入合计', d.in),
      statVM('输出合计', d.out),
      statVM('缓存读', d.cache_read,
        (Number(d.in) || 0) > 0 ? '占输入 ' + ZB.fmt.pct((Number(d.cache_read) || 0) / d.in) : undefined),
      statVM('请求数', d.requests),
      statVM('会话数', d.sessions)
    ];
    // 统计卡 v3：删缓存写/推理两张（实证恒 0）；会话数卡承载疑似重复计费口径
    return {
      dayReal, dayList, cols, legend, modelRows, cost,
      offPanels: opData && nopData ? [
        { title: '闲时任务消耗', note: '闲时任务时间窗内且走闲时票的请求（运行中插话后转本地套餐的部分计入常规）',
          stats: offStats(opData).concat([statVM('任务数', opData.tasks)]) },
        { title: '常规任务消耗', note: '总量−闲时', stats: offStats(nopData) }
      ] : null,
      stats: [
        // v9.2 全部总量（用户反馈加）：输入+输出全量。口径不变量：input 已含
        // cache_read，总量=in+out 即完整账（读+写+缓存读），副行显式标注缓存读
        // 部分防误解双算（tokensHTML 的 K/M/B 青色单位契约）。
        // v13 各卡附日序列 spark（T4 字段映射）：总量→日 in+out、主/子→日
        // main/sub 四字段、缓存读→日 cache_read、缓存占比→日比率（同口径
        // cache_read ÷ 当日输入，分母 0 记 0）；会话数无日字段不附。
        statVM('全部总量', (Number(t.main_in) || 0) + (Number(t.sub_in) || 0) +
          (Number(t.main_out) || 0) + (Number(t.sub_out) || 0),
          '输入+输出，其中缓存读 ' + ZB.fmt.tokensHTML(Number(t.cache_read) || 0),
          daySeq(d => (Number(d.main_in) || 0) + (Number(d.sub_in) || 0) +
            (Number(d.main_out) || 0) + (Number(d.sub_out) || 0))),
        statVM('主会话输入', t.main_in, undefined, daySeq(d => d.main_in)),
        statVM('主会话输出', t.main_out, undefined, daySeq(d => d.main_out)),
        statVM('子代理输入', t.sub_in, undefined, daySeq(d => d.sub_in)),
        statVM('子代理输出', t.sub_out, undefined, daySeq(d => d.sub_out)),
        // v18 缓存读卡带占比（统一规则：值槽 countUp 不动，副行「占输入合计
        // xx.x%」，分母与缓存占比卡同口径；分母 0 不显后缀）。
        statVM('缓存读', t.cache_read,
          inTotal > 0 ? '占输入合计 ' + ZB.fmt.pct(cacheRatio) : undefined,
          daySeq(d => d.cache_read)),
        // 比率卡走 html 直写（countUp 的 tokensHTML 口径不适用于 0..1 小数）
        { label: '缓存占比', html: ZB.fmt.pct(cacheRatio), extra: '缓存读 ÷ 输入合计',
          spark: daySeq(d => {
            const i = (Number(d.main_in) || 0) + (Number(d.sub_in) || 0);
            return i > 0 ? (Number(d.cache_read) || 0) / i : 0;
          }) },
        // v17 单日峰值卡：html 直写态（tokensHTML 终值直落，不经 countUp
        // ——缓存占比卡同款先例）；副行=MM-DD 日期+占窗口输入百分比（分母
        // winInSum 与峰值同口径，见 cols 后聚合注释）。date 契约 YYYY-MM-DD，
        // 异常长度回退原样；extra 槽不 esc（自产标记契约），日期段仍 esc
        // （后端字段，tip 同款防线）。全 0 窗口出「暂无数据」，不臆造 0 峰值。
        peakDay
          ? { label: '单日峰值',
              tip: '口径与按日图表柱高一致：当日输入合计（含缓存读，Σ模型输入）',
              html: ZB.fmt.tokensHTML(peakDay.inT),
              extra: ZB.esc(peakDay.date.length >= 10 ? peakDay.date.slice(5) : peakDay.date) +
                ' · 占窗口输入 ' + ZB.fmt.pct(peakDay.inT / winInSum) }
          : { label: '单日峰值', tip: '窗口内无输入数据', html: '暂无数据' },
        statVM('会话数', t.sessions, '疑似重复计费 ' + ZB.esc(t.phantom_sessions || 0) + ' · 窗口 ' + ZB.esc(t.days || dayList.length) + ' 天')
      ]
    };
  }

  // —— 视图模型→DOM（模板串）——
  // statCard/sparkHTML 已提升顶层共享（v19：/projects 台账页 renderStats
  // 复用同款模板与 countUp 入口，定义见 emptySVG 后）；本闭包只留 usage
  // 专有模板 costCard。
  // —— 成本 stat 卡（v4.5，借鉴 ccusage 成本估算）：val 不带 data-count——
  //    countUp 的 fmt.tokens 口径不适用货币值，模板直接写终值。v11 ¥ 契约：
  //    cny_rate>0 且 window_cny 为数值 → 优先显示 CNY（.usd 单位标注类复用）；
  //    否则回退 USD（旧后端 window_cny 缺失兼容，usd 字段后端恒保留）。
  //    priced=false 披露 unpriced_models 前几个（无参考价模型已计 0，不臆造
  //    价格）；参考价口径固定标注（z.ai 国际站 2026-09，pricing.json 可覆盖）。
  function costCard(cost) {
    const usd = Number(cost.window_usd) || 0;
    // 微额窗口（<1 美分）保 4 位小数，防 $0.00 掩盖真实消耗
    const fmtUSD = usd > 0 && usd < 0.01 ? usd.toFixed(4) : usd.toFixed(2);
    // CNY 微额阈值随面额放大：<0.1 元保 4 位小数（7.2 汇率下 1 美分≈7 分）
    const cny = Number(cost.window_cny) || 0;
    const fmtCNY = cny > 0 && cny < 0.1 ? cny.toFixed(4) : cny.toFixed(2);
    const useCny = Number(cost.cny_rate) > 0 && typeof cost.window_cny === 'number';
    const valHTML = useCny ? '¥' + fmtCNY + ' <span class="usd">CNY</span>'
      : '$' + fmtUSD + ' <span class="usd">USD</span>';
    // note 随币态分叉：USD 回退态不标「汇率折算 CNY」（文案须与显示值一致）。
    // v14 反馈 4 前端半（reviewer P1-1）：cost.currency=CNY（v14 内置表=
    // bigmodel 国区价）→ 估算基准直接标国区抓取口径，z.ai 国际站归属说法
    // 整句让位（防自相矛盾）；USD/旧后端缺字段 → 原国际站参考价文案不变
    // （手编 USD 文件兼容）。
    const cur = String(cost.currency || '').toUpperCase();
    const note = cur === 'CNY'
      ? '估算基准：CNY 国区按量价（bigmodel 2026-09-20 抓取） · pricing.json 可配'
      : (useCny ? '参考价：z.ai 国际站 2026-09 · 汇率折算 CNY · pricing.json 可配'
        : '参考价：z.ai 国际站 2026-09 · pricing.json 可配');
    const unpriced = Array.isArray(cost.unpriced_models) ? cost.unpriced_models.filter(Boolean) : [];
    const un = unpriced.slice(0, 2).map(m => ZB.esc(m)).join('、') +
      (unpriced.length > 2 ? ' 等 ' + unpriced.length + ' 个' : '');
    // v13 成本 spark（T4）：cost.days 日序列（cny 优先、回退态/缺 cny 用 usd，
    // 与上方币态分叉同判；契约 pricing.go costDay {date,usd,cny}）
    const cd = Array.isArray(cost.days) ? cost.days : [];
    const spark = cd.map(d => Number(useCny && typeof d.cny === 'number' ? d.cny : d.usd) || 0);
    return '<div class="card stat">' +
      '<div class="lbl" title="' + note + '">窗口折算成本（参考价估算）</div>' +
      '<div class="val">' + valHTML + '</div>' +
      '<div class="extra">' +
      (!cost.priced && unpriced.length ? un + ' 部分模型无参考价（未计价）<br>' : '') +
      note + '</div>' + sparkHTML(spark) + '</div>';
  }
  // —— 图表渲染层（T3 ECharts 迁移；数据层 usageVM 不动，只换渲染）——
  // 取色/色点类用模块级 chartColor/segDotCls（基建区，值源 ZB.PALETTE）。

  // 图表卡在 #content 之外静态存在（usage.html；v5 起本页无其他图表卡）：
  // render() 整体重建 #content innerHTML，卡放内部则 echarts 实例随每次
  // 数据刷新丢失。init 时机（IAB 致命项）：容器静态、文档流内恒有确定
  // 尺寸（#chartbody 显式高），animOK===null 未决期间禁 init——await
  // ZB.animOK 后 chartOpts 的 animation 开关已定，setOption 首帧即终值。
  const chartCardEl = document.getElementById('chart-card');
  const chartBodyEl = document.getElementById('chartbody');
  const chartNoteEl = document.getElementById('chartnote');
  let usageChart = null; // 惰性 init 一次；此后切 tab/切档只 setOption(notMerge)

  // 空态/降级：innerHTML 覆盖 canvas 前先 dispose（否则容器残留实例，
  // 之后重新 init 报 "already initialized"）。
  function usageChartFail(msgHTML) {
    if (usageChart) { usageChart.dispose(); usageChart = null; }
    if (chartBodyEl) chartBodyEl.innerHTML = '<div class="empty" style="padding:34px 20px"><p>' + msgHTML + '</p></div>';
  }

  // K/M/B 轴/柱标 rich 样式（v6，v7 提色）：n=数字（mono、现行轴字号色），
  // u=单位（正文字体非 mono、约 0.68 倍字号、weight 500、鲜艳青色）——
  // .nb-u 的 canvas 等价物（canvas 内 CSS 类不生效；错误图 zh/en rich
  // 同款就地声明先例）。T1b 起 u.color/n.color 经 ZB.PALETTE 读 theme.css
  // --cyan/--chart-ink（与 .nb-u 同源零手抄；n 字体为 --mono 的渲染等价
  // 缩写而非逐字相同）。函数化：色值随切主题重读（rich: tokenRich()）。
  const tokenRich = () => ({
    n: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), fontFamily: 'ui-monospace, Consolas, monospace' },
    u: {
      color: ZB.PALETTE.cyan, fontSize: ZB.fsz(7.5), fontWeight: 500,
      fontFamily: 'system-ui, -apple-system, "Segoe UI", Roboto, "Microsoft YaHei", sans-serif'
    }
  });

  // 双视图公共轴：X=类目（按日=日期 MM-DD 缩写，缺省分支；isDates=false
  //    即按模型视图=模型名 >14 字符截断加 …，tooltip 出全名），Y=token 量
  //    （fmt.tokens 缩写）。
  function usageAxes(cats, isDates) {
    return {
      xAxis: {
        type: 'category', data: cats,
        axisTick: { show: false },
        axisLine: { lineStyle: { color: ZB.rgba('edge', .25) } },
        axisLabel: {
          color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true,
          formatter: v => isDates === false
            ? (String(v).length > 14 ? String(v).slice(0, 14) + '…' : String(v))
            : String(v).slice(5)
        }
      },
      yAxis: {
        type: 'value',
        splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
        axisLabel: {
          color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true,
          formatter: v => ZB.fmt.tokensRich(v), rich: tokenRich()
        }
      }
    };
  }

  // —— 按日视图 option（纯函数）：X=日期，每日一根堆叠柱=当日输入
  //    （main_in+sub_in 含缓存读，与原手写柱总高同口径），柱内按模型
  //    分段（stack='day'；任何 token 只进一段——正交不变量）。tooltip
  //    回查 vm.cols 原始行（cache/out/phantom 不在 series 数据里），输出
  //    遵守「tip 即安全 HTML」契约：名字/日期 esc，数值 fmt.tokens 纯数字。 ——
  function dayOption(vm) {
    // series 名集合：窗口 legend（色序 c1..c6+其他）在前；各日出现但不
    // 在窗口前 6 的模型名追加为独立灰 series（原手写渲染同款：灰段显示、
    // tip 独立列名——数据点不丢，Σseries 恒等于各日 inT）。
    const names = vm.legend.map(g => g.name);
    const nameSet = {};
    names.forEach(n => { nameSet[n] = true; });
    for (const c of vm.cols) for (const s of c.segs) {
      if (!nameSet[s.name]) { nameSet[s.name] = true; names.push(s.name); }
    }
    const series = names.map((n, i) => ({
      name: n, type: 'bar', stack: 'day',
      color: chartColor(i),
      barMaxWidth: 34,
      data: vm.cols.map(c => {
        const hit = c.segs.filter(x => x.name === n);
        return hit.length ? hit.reduce((a, x) => a + x.v, 0) : 0;
      })
    }));
    // 正交自检（领域致命项 4）：渲染层每列 Σseries 值必须等于 VM inT
    // （=原实现柱总高）；series 对齐漏名/漏段在此立即暴露。
    vm.cols.forEach((c, idx) => {
      const sum = series.reduce((a, s) => a + (Number(s.data[idx]) || 0), 0);
      console.assert(Math.abs(sum - c.inT) < 1, '按日渲染分段非正交', c.date, sum, c.inT);
    });
    const base = ZB.chartOpts();
    return Object.assign(base, usageAxes(vm.cols.map(c => c.date)), {
      legend: {
        top: 0, right: 0, type: 'scroll',
        icon: 'roundRect', itemWidth: 14, itemHeight: 4,
        textStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12) },
        data: names
      },
      tooltip: Object.assign(base.tooltip, {
        trigger: 'axis',
        axisPointer: { type: 'shadow', shadowStyle: { color: ZB.rgba('edge', .06) } },
        formatter: params => {
          if (!params || !params.length) return '';
          const c = vm.cols[params[0].dataIndex] || {};
          // 无模型数据兜底（legend 空）只出合计行，避免「输入」段与合计重复
          const segLines = vm.legend.length ? c.segs.map(s =>
            '<div class="kv"><i class="dot ' + segDotCls(names.indexOf(s.name)) + '"></i><span class="k">' +
            ZB.esc(s.name) + '</span><b class="v v-in">' + ZB.fmt.tokensHTML(s.v) + '</b></div>').join('') : '';
          // v6 行序规则：汇总行块首/块尾、分项居中——日期 → 当日输入合计
          // → 其中缓存读（内联占比，分母 0 不显后缀）→ 模型分段 → 输出。
          const cachePct = c.inT > 0 ? ' · ' + ZB.fmt.pct(c.cacheRead / c.inT) : '';
          return '<div class="tip-date">' + ZB.esc(c.date) + '</div>' +
            '<div class="kv"><i class="dot d-total"></i><span class="k">当日输入合计</span><b class="v v-total">' + ZB.fmt.tokensHTML(c.inT) + '</b></div>' +
            '<div class="kv"><i class="dot d-cache"></i><span class="k">其中缓存读</span><b class="v v-cache">' + ZB.fmt.tokensHTML(c.cacheRead) + cachePct + '</b></div>' +
            segLines +
            '<div class="kv"><i class="dot d-out"></i><span class="k">输出合计</span><b class="v v-out">' + ZB.fmt.tokensHTML(c.outT) + '</b></div>' +
            (c.phantom ? '<div class="kv"><i class="dot d-warn"></i><span class="k">疑似重复计费</span><b class="v v-warn">' + ZB.esc(c.phantom) + '</b></div>' : '');
        }
      }),
      series
    });
  }
  // —— 按模型视图 option（纯函数，v12 重写）：每模型一根柱、柱内三段
  //    堆叠（stack='m'）——非缓存输入/缓存读/输出 三段正交（任何 token
  //    只进一段；VM 聚合不变量 nonCache+cacheRead==mIn）。柱高=三段之和
  //    =该模型窗口总消耗（in+out）。图例=三个段名（可点隐藏段）；v12 前
  //    的「图例=参与模型集」（selModels/effectiveSelModels）随并列柱退役
  //    ——段名回写模型选择集会污染按日视图语义，参与集交互整体移除。
  //    X 轴=模型名（窗口总 in 降序，超长截断见 usageAxes）。 ——
  function modelOption(vm) {
    // 段定义与 chartColor 同索引（chart-1/2/3，读主题令牌七主题自动适配）；
    // tip 色点 segDotCls 同源（c1..c3 与柱段色一致）。
    const SEG = [
      { name: '非缓存输入', key: 'nonCache', i: 0, vc: 'v-in' },
      { name: '缓存读', key: 'cacheRead', i: 1, vc: 'v-cache' },
      { name: '输出', key: 'out', i: 2, vc: 'v-out' }
    ];
    const series = SEG.map(s => ({
      name: s.name, type: 'bar', stack: 'm',
      color: chartColor(s.i),
      barMaxWidth: 34,
      itemStyle: { borderRadius: [2, 2, 0, 0] },
      data: vm.modelRows.map(r => Number(r[s.key]) || 0)
    }));
    // 正交自检（学按日双层守卫——渲染层）：每模型 nonCache+cacheRead 必须
    // 等于 VM 矩阵聚合 in（mIn）；对齐漏段/漏行在此立即暴露。
    vm.modelRows.forEach(r => {
      const segIn = (Number(r.nonCache) || 0) + (Number(r.cacheRead) || 0);
      if (Math.abs(segIn - (Number(r.mIn) || 0)) >= 1)
        console.warn('按模型渲染分段非正交', r.model, segIn, r.mIn);
    });
    const base = ZB.chartOpts();
    return Object.assign(base, usageAxes(vm.modelRows.map(r => r.model), false), {
      legend: {
        top: 0, right: 0, type: 'scroll',
        icon: 'roundRect', itemWidth: 14, itemHeight: 4,
        textStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12) },
        data: SEG.map(s => s.name)
      },
      tooltip: Object.assign(base.tooltip, {
        trigger: 'axis',
        axisPointer: { type: 'shadow', shadowStyle: { color: ZB.rgba('edge', .06) } },
        // v6 行序契约：模型全名（顶）→ 输入合计（内联「· 缓存读 xx%」，
        // 占比分母=该模型 nonCache+cacheRead，分母 0 不显后缀）→ 分项：
        // 非缓存输入/缓存读/输出（底，与柱段同色同序）。缓存读不再单独
        // 成行——分项已含缓存读段，重复列同值有双算观感。名字 esc、数值
        // 纯数字（tip 契约）。
        formatter: params => {
          if (!params || !params.length) return '';
          const r = vm.modelRows[params[0].dataIndex] || {};
          const inSum = (Number(r.nonCache) || 0) + (Number(r.cacheRead) || 0);
          const cachePct = inSum > 0
            ? ' · 缓存读 ' + ZB.fmt.pct((Number(r.cacheRead) || 0) / inSum) : '';
          const lines = SEG.map(s =>
            '<div class="kv"><i class="dot ' + segDotCls(s.i) + '"></i><span class="k">' +
            ZB.esc(s.name) + '</span><b class="v ' + s.vc + '">' +
            ZB.fmt.tokensHTML(r[s.key]) + '</b></div>').join('');
          return '<div class="tip-date">' + ZB.esc(r.model) + '</div>' +
            '<div class="kv"><i class="dot d-total"></i><span class="k">输入合计</span><b class="v v-total">' +
            ZB.fmt.tokensHTML(inSum) + cachePct + '</b></div>' + lines;
        }
      }),
      series
    });
  }

  function renderChartBody() {
    if (!chartBodyEl || !lastVM) return;
    if (!window.echarts) { usageChartFail('ECharts 加载失败，用量图表不可用'); return; }
    if (chartNoteEl) {
      chartNoteEl.textContent = chartView === 'day'
        ? (lastVM.dayReal
          ? '柱=每日输入总量（含缓存重复计），柱内按真实日×模型分布分段（任何 token 只进一段）'
          : '柱=每日输入总量（含缓存重复计），柱内按模型分段（旧快照无日×模型矩阵，按窗口占比推算，任何 token 只进一段）')
        : '按模型：每柱一个模型（窗口总 in 降序），柱内三段＝非缓存输入／缓存读／输出（任何 token 只进一段），柱高＝该模型总消耗；点图例隐藏段，悬停看明细';
    }
    if (chartView === 'model') {
      if (!lastVM.modelRows.length) { usageChartFail('窗口内无模型数据'); return; }
      // 旧快照无日×模型矩阵（dayReal=false）：按模型日期轴无数据源，显式
      // 降级提示而非渲染全零柱图（重跑 analyze 即回真矩阵）。
      if (!lastVM.dayReal) { usageChartFail('旧快照无日×模型矩阵<br>重跑 zb analyze 后此视图可用'); return; }
    }
    const curOpt = () => chartView === 'day' ? dayOption(lastVM) : modelOption(lastVM);
    if (usageChart) {
      usageChart.setOption(curOpt(), true); // notMerge：换 tab/换窗全量替换，防旧系列残留
      return;
    }
    ZB.animOK.then(() => {
      // 回调内现算：探测窗口（≤80ms）内可能已切 tab/换档，禁用陈旧 opt
      if (usageChart) { usageChart.setOption(curOpt(), true); return; }
      chartBodyEl.innerHTML = ''; // 清降级提示/skeleton 占位后再 init
      usageChart = echarts.init(chartBodyEl);
      // 图例纯显示开关（v12）：按模型 tab 图例=三个段名——回写 selModels
      // 会把段名污染进模型选择集（v12 前参与集交互随并列柱退役，
      // selModels 已删），两个 tab 的图例点击都只改本图渲染、不回写任何
      // 状态；仅保留「至少 1 个可见」回滚（取消到 0 个时回滚该次点击，
      // 图不空转）。
      usageChart.on('legendselectchanged', ev => {
        if (Object.keys(ev.selected).some(k => ev.selected[k])) return;
        ev.selected[ev.name] = true;
        usageChart.setOption({ legend: { selected: ev.selected } });
      });
      usageChart.setOption(curOpt());
    });
  }

  function render(data) {
    const vm = usageVM(data);
    lastVM = vm;
    if (!(data.days || []).length) {
      if (chartCardEl) chartCardEl.style.display = 'none'; // 空数据隐藏图表卡（静态卡在 #content 外）
      contentEl.innerHTML = '<div class="card"><div class="empty">' + emptySVG('chart') +
        '<p>尚无用量数据<br>先跑 <b>zb analyze</b>，数据就位后此页自动填充</p></div></div>';
      return;
    }
    if (chartCardEl) chartCardEl.style.display = '';
    // v18 闲时/非闲时双面板：offPanels 缺失（API 节省略）整块不渲染；面板
    // =.card 内嵌同款 statgrid（.card h3 青条标题样式复用）。
    const offPanelsHTML = (vm.offPanels || []).map(p =>
      '<div class="card" style="margin-top:0.875rem"><h3>' + ZB.esc(p.title) + '</h3>' +
      '<div class="sub">' + ZB.esc(p.note) + '</div>' +
      '<div class="grid statgrid">' + p.stats.map(statCard).join('') + '</div></div>').join('');
    contentEl.innerHTML =
      '<div class="grid statgrid">' + vm.stats.map(statCard).join('') +
      (vm.cost ? costCard(vm.cost) : '') + '</div>' + // 成本卡：cost 节缺失整卡不渲染
      offPanelsHTML;
    renderChartBody();
    ZB.anim.countAll(contentEl);
  }

  let loadSeq = 0; // 竞态守卫（v4.5）：主范围四档快速切换时旧响应按序号丢弃

  function load() {
    const seq = ++loadSeq;
    ZB.api.get('/api/usage?days=' + days).then(r => {
      if (seq !== loadSeq) return; // 已有更新请求发出，本响应作废
      if (!r.ok) {
        contentEl.innerHTML = '<div class="card"><div class="empty"><p>错误（' + r.code + '）：' +
          ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div></div>';
        return;
      }
      render(r.data); // 动态数据直接终态：不重放渐显（历史回归教训）
    }).catch(e => {
      if (seq !== loadSeq) return;
      contentEl.innerHTML = '<div class="card"><div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div></div>';
    });
  }

  rangeEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-days]');
    if (!btn) return;
    days = btn.getAttribute('data-days');
    rangeEl.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
    load(); // 四档切换重拉（days=1|7|30|all）
    if (loadDirs) loadDirs(); // 按项目消耗卡跟主范围同窗口联动（v4.5）
    if (loadSpeed) loadSpeed(); // 速度卡窗口已独立（2026-11-25 v2）；此处仅触发同参数重拉刷新数据
  });

  // —— （v5：异常趋势卡与性能面板卡已整体迁至 review「统计」页——统计观测
  //    归口统计页；控制器代码见 pages.review，两卡 DOM 见 review.html。） ——

  // —— 按项目消耗（v4.5，借鉴 ccusage 会话分解）：窗口跟随主范围四档
  //    （页首 rangebtns 切换时联动刷新），卡在 #content 外静态存在（同
  //    trend-card 同款先例——v5 该卡已迁 review 页（统计页），布局原则不变）。横条 Y=目录短路径（tip 回查完整路径），X=输入
  //    tokens；后端已 top10（in 降序），前端 slice 防御。 ——
  const dirsCardEl = document.getElementById('dirs-card');
  const dirsBodyEl = document.getElementById('dirschart');
  const dirsNoteEl = document.getElementById('dirsnote');
  let dirsChart = null;
  let dirsSeq = 0;       // 竞态守卫（v4.5）：同款请求版本号
  let loadDirs = null;   // echarts 可用且容器存在时由下方块赋值（严格模式块级
                         // 函数不外提；主范围切换处按 null 判空调用）

  if (dirsCardEl && dirsBodyEl && window.echarts) {
    // days 映射：主范围 'all' → 0（parseTrendDays 契约 0=全部；'all' 字符串
    // 会走非法回退 7），'1'|'7'|'30' 原样。
    const dirsDaysParam = () => (days === 'all' ? 0 : days);
    function dirsOption(data) {
      const rows = (data.dirs || []).slice(0, 10); // 后端 top10；防御再裁
      const base = ZB.chartOpts();
      return Object.assign(base, {
        grid: { left: 12, right: 64, top: 10, bottom: 6, containLabel: true },
        tooltip: Object.assign(base.tooltip, {
          trigger: 'axis',
          axisPointer: { type: 'shadow', shadowStyle: { color: ZB.rgba('edge', .06) } },
          formatter: params => {
            if (!params || !params.length) return '';
            const r = rows[params[0].dataIndex] || {};
            return '<div class="tip-date mono">' + ZB.esc(r.dir || '—') + '</div>' +
              '<div class="kv"><i class="dot d-in"></i><span class="k">输入</span><b class="v v-in">' + ZB.fmt.tokensHTML(r.in) + '</b></div>' +
              '<div class="kv"><i class="dot d-out"></i><span class="k">输出</span><b class="v v-out">' + ZB.fmt.tokensHTML(r.out) + '</b></div>' +
              '<div class="kv"><i class="dot d-total"></i><span class="k">请求数</span><b class="v v-total">' + ZB.fmt.num(r.requests) + '</b></div>' +
              '<div class="kv"><i class="dot d-total"></i><span class="k">会话数</span><b class="v v-total">' + ZB.fmt.num(r.sessions) + '</b></div>';
          }
        }),
        xAxis: {
          type: 'value',
          splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
          axisLabel: {
            color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11),
            formatter: v => ZB.fmt.tokensRich(v), rich: tokenRich()
          }
        },
        yAxis: {
          type: 'category',
          inverse: true, // in 降序数据倒置 → 消耗最大者在顶部
          data: rows.map(r => r.short || r.dir || '—'), // 空 dir（ghost 会话聚合）显示 —
          axisTick: { show: false },
          axisLine: { lineStyle: { color: ZB.rgba('edge', .25) } },
          axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), width: 150, overflow: 'truncate' }
        },
        series: [{
          type: 'bar',
          data: rows.map(r => Number(r.in) || 0),
          barMaxWidth: 18,
          itemStyle: { borderRadius: [0, 3, 3, 0] },
          // 同青→蓝渐变（科幻 HUD 观感；条长=输入 tokens 终值直落）
          color: {
            type: 'linear', x: 0, y: 0, x2: 1, y2: 0,
            colorStops: [
              { offset: 0, color: ZB.rgba('chart1', .30) },
              { offset: 1, color: ZB.PALETTE.chart[0] }
            ]
          },
          label: {
            show: true, position: 'right',
            color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11),
            formatter: p => ZB.fmt.tokensRich(p.value), rich: tokenRich()
          }
        }]
      });
    }
    function dirsFail(msgHTML) {
      if (dirsChart) { dirsChart.dispose(); dirsChart = null; }
      dirsBodyEl.innerHTML = '<div class="empty" style="padding:34px 20px"><p>' + msgHTML + '</p></div>';
    }
    loadDirs = function () {
      const seq = ++dirsSeq; // 竞态守卫：主范围快速切换时旧响应整包丢弃
      ZB.api.get('/api/dirs?days=' + dirsDaysParam()).then(r => {
        if (seq !== dirsSeq) return;
        if (!r.ok || !r.data || !Array.isArray(r.data.dirs)) {
          dirsFail('按项目消耗暂不可用' +
            (r.data && r.data.error ? '：' + ZB.esc(r.data.error) : ''));
          return;
        }
        if (!r.data.dirs.length) { dirsFail('窗口内无项目消耗数据'); return; }
        if (dirsNoteEl) {
          // top10 覆盖比例：Σ条目 in / total_in（total_in 含截断外目录）
          const total = Number(r.data.total_in) || 0;
          const covered = r.data.dirs.reduce((a, d) => a + (Number(d.in) || 0), 0);
          dirsNoteEl.textContent = '条=窗口输入 tokens（含缓存读，按会话目录聚合）' +
            (total > 0 ? ' · Top10 覆盖窗口输入 ' + ZB.fmt.pct(covered / total) : '') +
            ' · 悬停看完整路径与输出/请求/会话数';
        }
        if (dirsChart) {
          dirsChart.setOption(dirsOption(r.data), true); // notMerge：换窗全量替换
          return;
        }
        ZB.animOK.then(() => {
          if (seq !== dirsSeq) return;
          if (dirsChart) { dirsChart.setOption(dirsOption(r.data), true); return; }
          dirsBodyEl.innerHTML = ''; // 清 skeleton/空态占位后再 init
          dirsChart = echarts.init(dirsBodyEl);
          dirsChart.setOption(dirsOption(r.data));
        });
      }).catch(e => { if (seq === dirsSeq) dirsFail('请求失败: ' + ZB.esc(String(e))); });
    };
    window.addEventListener('resize', () => { if (dirsChart) dirsChart.resize(); });
    dirsBodyEl.innerHTML = '<div class="skeleton" style="height:300px"></div>';
    loadDirs();
  } else if (dirsCardEl) {
    const el = dirsCardEl.querySelector('#dirschart');
    if (el) el.innerHTML = '<div class="empty" style="padding:34px 20px"><p>ECharts 加载失败，按项目消耗不可用</p></div>';
  }

  // —— 请求速度折线（2026-11-25 v2 按模型分线，对标 GLM 官网速度表）：
  //    每模型一条 tok/s 曲线（解码口径=输出÷(时长−首token)；首 token
  //    缺失/≤0/≥时长退化端到端，服务端 SpeedSeries 契约）。模型按请求
  //    数降序最多 8 条；窗口四档 1时/6时/24时/7日（卡头 data-win tab，
  //    默认 24h）独立于页首主范围——换窗必重拉（服务端按窗口聚桶）。
  //    窗口>800s 桶宽=span/800 秒对齐（「大概曲线」，sampled=true 注记）；
  //    悬停 tooltip：逐系列即时点+小时块（hours 聚合，每模型 n/均/峰）。
  //    卡在 #content 外静态存在（同 dirs-card 布局不变量）。数据源
  //    zkb-latency.db 镜像库（约 5 分钟延迟，注记常驻）。图例多选互不
  //    排斥（原生行为，无单显接管）；系列色 PALETTE.chart 轮转 6 色、
  //    溢出兜底 other。 ——
  const speedCardEl = document.getElementById('speed-card');
  const speedBodyEl = document.getElementById('speedchart');
  const speedNoteEl = document.getElementById('speednote');
  const speedTabsEl = document.getElementById('speedtabs');
  let speedChart = null; // 惰性 init 一次；此后换窗只 setOption（数据另行重拉）
  let speedWin = '24h';  // 卡片窗口四档：'1h'|'6h'|'24h'|'7d'（独立于页首主范围）
  let speedData = null;  // 最近一次响应缓存（option 纯函数与 tooltip 小时块共用）
  let speedSeq = 0;      // 竞态守卫：窗口/主范围快速切换时旧响应整包丢弃
  let loadSpeed = null;  // echarts 可用且容器存在时由下方块赋值

  // ms → 「MM-DD HH:mm」轴/tooltip 头标签（本图专用：time 轴刻度需到分；
  // 与按日图的 MM-DD 类目口径不同，不复用 usageAxes）。
  const speedP2 = n => (n < 10 ? '0' + n : '' + n);
  const speedTsLabel = ms => {
    const d = new Date(ms);
    return speedP2(d.getMonth() + 1) + '-' + speedP2(d.getDate()) + ' ' +
      speedP2(d.getHours()) + ':' + speedP2(d.getMinutes());
  };
  // 图例短名：取最后一个 '/' 或 ':' 后段（路径型模型名去前缀），>20 字符
  // 截 19+'…'（legend 空间约束，20 容许 deepseek-v4.1-flash 全名）；
  // tooltip 用不截全段 speedModelTail。
  const speedModelTail = m => {
    const s = String(m || '');
    const i = Math.max(s.lastIndexOf('/'), s.lastIndexOf(':'));
    return i >= 0 ? s.slice(i + 1) : s;
  };
  const speedModelShort = m => {
    const t = speedModelTail(m);
    return t.length > 20 ? t.slice(0, 19) + '…' : t;
  };

  function speedFail(msgHTML) {
    if (speedChart) { speedChart.dispose(); speedChart = null; }
    if (speedBodyEl) speedBodyEl.innerHTML = '<div class="empty" style="padding:34px 20px"><p>' + msgHTML + '</p></div>';
  }

  // option 纯函数（读 speedData）：time 轴多模型平滑曲线，series data=[[ts,v]]
  // （桶均值点）。
  // 连续化：稀疏请求序列在时间轴上间隔不均，直接连线会留长直线段、smooth
  // 也会在空档上拉平；按桶宽对每个相邻点对线性补点，使曲线在时间轴上
  // 全程连续（用户要求「全部连上、平滑」——空档补点是估计值，真实请求
  // 点不变，峰值仍见悬停与小时块「峰」）。
  function speedSeriesData(points, bucketMs) {
    const pts = (points || [])
      .map(p => [Number(p.ts) || 0, Number(p.v) || 0])
      .filter(p => p[0] > 0)
      .sort((a, b) => a[0] - b[0]);
    const out = [];
    for (let i = 0; i < pts.length; i++) {
      out.push(pts[i]);
      const next = pts[i + 1];
      if (!next) break;
      const gap = next[0] - pts[i][0];
      if (bucketMs <= 0 || gap <= bucketMs * 1.5) continue; // 已足够密
      const steps = Math.min(1200, Math.max(1, Math.round(gap / bucketMs)));
      for (let k = 1; k < steps; k++) {
        const r = k / steps;
        out.push([pts[i][0] + gap * r, pts[i][1] + (next[1] - pts[i][1]) * r]);
      }
    }
    return out;
  }

  // 趋势平滑：在重采样序列上做居中滑动平均（窗口 win 点，不跨 null 段），
  // 压掉逐请求锯齿让曲线可读（用户要求「更平滑」）；真实峰值仍在悬停值
  // 与小时块「峰」字段里。
  function speedSmooth(points, win) {
    const out = [];
    let seg = [];
    const flush = () => {
      const n = seg.length;
      const half = win >> 1;
      for (let i = 0; i < n; i++) {
        const lo = Math.max(0, i - half), hi = Math.min(n - 1, i + half);
        let sum = 0;
        for (let k = lo; k <= hi; k++) sum += seg[k][1];
        out.push([seg[i][0], sum / (hi - lo + 1)]);
      }
      seg = [];
    };
    points.forEach(p => {
      if (p[1] == null) { flush(); out.push(p); return; }
      seg.push(p);
    });
    flush();
    return out;
  }

  function speedOption() {
    const data = speedData || {};
    const series = Array.isArray(data.series) ? data.series : [];
    const bucketMs = Number(data.bucket_ms) || 0;
    // 先重采样+平滑，再按平滑后数据取轴上限：避免被视觉上已平滑掉的
    // 孤立尖峰（本机实测 p50≈127 / max≈491）拉高轴、压平主体。
    // 平滑窗口 9 点（24h 桶≈16 分钟）：窗口 5 压不住逐请求锯齿（实拍）。
    const prepared = series.map(s => speedSmooth(speedSeriesData(s.points, bucketMs), 9));
    const allV = [];
    prepared.forEach(pts => pts.forEach(p => {
      const v = p[1];
      if (v != null && v > 0) allV.push(v);
    }));
    allV.sort((a, b) => a - b);
    const p995 = allV.length ? allV[Math.min(allV.length - 1, Math.floor(allV.length * 0.995))] : 0;
    const base = ZB.chartOpts();
    const lines = series.map((s, i) => ({
      name: speedModelShort(s.model),
      type: 'line',
      data: prepared[i],
      color: ZB.PALETTE.chart[i % 6] || ZB.PALETTE.other,
      // 数据已全程连续补点（无 null），connectNulls 仅防御；smooth 圆滑折角。
      symbol: 'none', smooth: 0.3, connectNulls: true, lineStyle: { width: 2 },
      emphasis: { focus: 'none' }
    }));
    return Object.assign(base, {
      legend: {
        top: 0, right: 0, icon: 'roundRect', itemWidth: 14, itemHeight: 4,
        textStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12) },
        data: lines.map(l => l.name) // 多选互不排斥：无 selected 单映射
      },
      tooltip: Object.assign(base.tooltip, {
        trigger: 'axis',
        // confine：浮层限制在图表容器内（窄卡右缘/顶部不再溢出压住图例或卡头）
        confine: true,
        axisPointer: { type: 'line', lineStyle: { color: ZB.rgba('edge', .35) } },
        // 契约行序：时刻头 → 逐系列（色点 pr.marker 与系列同色、名字取不
        // 截全段 esc、即时值 tok/s）→ 小时块（在 hours 里找 h≤ts<h+36e5
        // 条目：每模型 n/均/峰；块头=h 的本地 Hours，禁二次时区推导）。
        // 数值纯数字、名字全走 esc，tip 即安全 HTML。
        formatter: params => {
          if (!params || !params.length) return '';
          const ts = Number(params[0].value && params[0].value[0]) || 0;
          let html = '<div class="tip-date">' + speedTsLabel(ts) + '</div>';
          params.forEach(pr => {
            const src = series[pr.seriesIndex] || {};
            const v = Number(pr.value && pr.value[1]) || 0;
            html += '<div class="kv">' + pr.marker +
              '<span class="k">' + ZB.esc(speedModelTail(src.model || pr.seriesName)) + '</span>' +
              '<b class="v v-in">' + v.toFixed(1) + ' tok/s</b></div>';
          });
          // 小时块：逐系列查 hours（该小时无请求即无行）；hits 与 series 同序。
          const hits = series.map(s => (s.hours || []).find(h =>
            Number(h.h) <= ts && ts < Number(h.h) + 36e5));
          const hit0 = hits.find(Boolean);
          if (hit0) {
            html += '<div class="tip-date">' + speedP2(new Date(Number(hit0.h)).getHours()) + ':00 时段</div>';
            series.forEach((s, si) => {
              const h = hits[si];
              if (!h) return;
              // no-dot：本行无色点，需降为三列 grid（否则键名挤进 8px 色点
              // 列，与数值行文字重叠——实拍 bug，theme.css .kv.no-dot 配套）
              html += '<div class="kv no-dot"><span class="k">' + ZB.esc(speedModelShort(s.model)) +
                '</span><b class="v v-in">' + (Number(h.n) || 0) + ' 次 · 均 ' +
                (Number(h.avg) || 0).toFixed(1) + ' · 峰 ' + (Number(h.max) || 0).toFixed(1) +
                ' tok/s</b></div>';
            });
          }
          return html;
        }
      }),
      xAxis: {
        type: 'time',
        axisTick: { show: false },
        axisLine: { lineStyle: { color: ZB.rgba('edge', .25) } },
        axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => speedTsLabel(v) }
      },
      yAxis: {
        type: 'value', name: 'tok/s',
        // scale+边距：速度是相对量，无需零基线——零基线会让孤立的单请求
        // 尖峰（200~500）把主体 75~170 的波动压成一条平线（实拍反馈）；
        // 上限再按 P99.5 封顶，极端尖峰不主导轴范围。
        scale: true,
        min: v => Math.floor(Number(v.min) * 0.85),
        max: v => Math.ceil(p995 > 0
          ? Math.min(Number(v.max) * 1.05, p995 * 1.12)
          : Number(v.max) * 1.05),
        nameTextStyle: { color: ZB.PALETTE.ink2, fontSize: ZB.fsz(11), align: 'right' },
        splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
        // 数值紧凑化走 ZB.fmt.num（errchart y 轴同款先例），字号经 fsz 对齐档位
        axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => ZB.fmt.num(v) }
      },
      series: lines
    });
  }

  function renderSpeedChart() {
    if (!speedBodyEl || !speedData) return;
    if (!window.echarts) { speedFail('ECharts 加载失败，速度图不可用'); return; }
    if (speedChart) {
      speedChart.setOption(speedOption(), true); // notMerge：换窗全量替换，防旧线残留
      return;
    }
    ZB.animOK.then(() => {
      // 回调内现算：探测窗口（≤80ms）内可能已换窗，禁用陈旧 opt
      if (!speedData) return;
      if (speedChart) { speedChart.setOption(speedOption(), true); return; }
      speedBodyEl.innerHTML = ''; // 清 skeleton/空态占位后再 init
      speedChart = echarts.init(speedBodyEl);
      speedChart.setOption(speedOption()); // 图例多选=原生行为，无 legendselectchanged 接管
    });
  }

  function syncSpeedTabs() {
    if (!speedTabsEl) return;
    speedTabsEl.querySelectorAll('button').forEach(b =>
      b.classList.toggle('active', b.getAttribute('data-win') === speedWin));
  }
  if (speedTabsEl) {
    speedTabsEl.addEventListener('click', ev => {
      const btn = ev.target.closest('button[data-win]');
      if (!btn) return;
      const w = btn.getAttribute('data-win');
      if (w === speedWin) return;
      speedWin = w;
      syncSpeedTabs();
      loadSpeed(); // 窗口变了必须重拉（服务端按窗口聚桶），非就地 setOption
    });
  }

  if (speedCardEl && speedBodyEl && window.echarts) {
    // 窗口映射：卡头四档 → ms（独立于页首主范围；to=当下）；未知档防御回落 24h。
    loadSpeed = function () {
      const seq = ++speedSeq;
      const span = { '1h': 36e5, '6h': 6 * 36e5, '24h': 24 * 36e5, '7d': 7 * 864e5 }[speedWin] || 24 * 36e5;
      const to = Date.now(), from = to - span;
      ZB.api.get('/api/usage/speed?from=' + from + '&to=' + to).then(r => {
        if (seq !== speedSeq) return;
        if (!r.ok || !r.data || !Array.isArray(r.data.series)) {
          speedFail('速度数据暂不可用' +
            (r.data && r.data.error ? '：' + ZB.esc(r.data.error) : ''));
          return;
        }
        speedData = r.data;
        if (!speedData.series.length) { speedFail('窗口内无请求速度数据'); return; }
        if (speedNoteEl) {
          speedNoteEl.textContent = '每模型一条曲线（解码口径，首token缺失退化端到端）· 窗口>800s 按秒对齐桶均值（大概曲线）· 镜像数据约 5 分钟延迟 · 平滑曲线（空档线性补点）· Y 轴按 P99.5 封顶（峰值见悬停）' +
            (speedData.sampled ? ' · 当前窗口已聚合' : '');
        }
        renderSpeedChart();
      }).catch(e => { if (seq === speedSeq) speedFail('请求失败: ' + ZB.esc(String(e))); });
    };
    window.addEventListener('resize', () => { if (speedChart) speedChart.resize(); });
    loadSpeed();
  } else if (speedCardEl) {
    const el = speedCardEl.querySelector('#speedchart');
    if (el) el.innerHTML = '<div class="empty" style="padding:34px 20px"><p>ECharts 加载失败，请求速度不可用</p></div>';
  }

  // 图表卡静态化后 charttabs 不在 #content 内：挂卡级委托（卡在页面常驻，
  // 绑定一次）；切换走 lastVM 就地 setOption，不重拉 API。
  if (chartCardEl) {
    chartCardEl.addEventListener('click', ev => {
      const btn = ev.target.closest('#charttabs button[data-view]');
      if (!btn) return;
      const v = btn.getAttribute('data-view');
      if (v === chartView) return;
      chartView = v;
      document.querySelectorAll('#charttabs button').forEach(b => b.classList.toggle('active', b === btn));
      renderChartBody(); // 双 tab 共用 lastVM 就地 setOption 重渲染（不重拉 API）
    });
  }
  window.addEventListener('resize', () => { if (usageChart) usageChart.resize(); });
  // T1b 切主题重渲注册（applyTheme 刷 PALETTE 后回调）：usage 双图走
  // renderChartBody 既有入口（内部守卫 lastVM/echarts，未 init/空数据 no-op）；
  // dirs 无闭包缓存数据，走既有重建函数 loadDirs 重拉（本地端点，代价可忽略）。
  ZB._paletteRerenders.push(() => renderChartBody());
  ZB._paletteRerenders.push(() => { if (loadDirs) loadDirs(); });
  ZB._paletteRerenders.push(() => { if (loadSpeed) loadSpeed(); }); // 速度卡同款重拉
  load();
};

// ------------------------- sessions（会话） -------------------------
pages.sessions = function () {
  const statusEl = document.getElementById('status');
  const contentEl = document.getElementById('content');
  const sessBody = document.getElementById('sessbody');
  const groupChk = document.getElementById('sess-group');

  // —— v9：原「页顶会话统计表」与「按日会话列表」合并为单表。数据统一
  //    /api/ops/stats?scope=session（v10 起全库口径跨日合并，后端 last_ts
  //    降序；v11 起去截断上限、1000/段全量分段读）。列头点击排序（首击=该键降序，降↔升循环；tie-break=
  //    last_ts 再 sid，禁依赖原始顺序）；「按项目分组展开」复选框
  //    （id=sess-group，localStorage zb-sess-group 记忆）；会话行每页
  //    ZB.getPageSize()（10/20 全局可选默认 20，组头不计行数，跨页组头
  //    重复渲染）；行点击 tr[data-sid] 开异常详情（弹窗按 sid 全期拉
  //    /api/sessions/{id}/anomalies，与日期无关）。
  //    错误图点击的 errFilter 宽匹配继续作用本表：stats 行 errors>0 ⟺
  //    日列表口径「含 tool_errors 异常」（errors 即该异常计数求和）。——
  let allRows = [];            // 全量合并行
  let sortKey = 'date';        // 当前排序键（默认日期=last_ts 降序=最近活跃在前）
  let sortDesc = true;
  let grouped = true;          // 按项目分组展开
  let page = 1;                // 页码（排序/模式切换重置 1）
  let errFilter = '';          // 错误图选中分类（''=不过滤；再点同一柱取消）
  let errCats = [];            // /api/errors/summary 聚合（全库，不随筛选变）
  const collapsed = new Set(); // 已折叠组（组键=directory，空串=未知项目）

  // 项目列 basename：F:/code/proj → proj（v10 反馈删 …\ 前缀只显
  // 末段名；全路径走行内 title 悬浮 + 组头完整显示两通道）。
  function dirBase(dir) {
    const parts = String(dir || '').split(/[\\/]+/).filter(Boolean);
    return parts.length ? parts[parts.length - 1] : String(dir || '');
  }

  // 过滤口径（宽匹配）：errFilter 非空时只显示含错误的会话（category 与
  // 异常 type 无法逐条对齐，按「有错误」收窄）。
  function filteredRows() {
    if (!errFilter) return allRows;
    return allRows.filter(r => r.errors > 0);
  }

  function rowVal(r) {
    switch (sortKey) {
      case 'date': return r.lastTs;
      case 'directory': return r.group;
      case 'title': return r.label;
      case 'total': return r.total;
      case 'requests': return r.requests;
      case 'errors': return r.errors;
      default: return r.errorRate; // 'error_rate'
    }
  }

  // 排序比较器：主键受方向控制；相等时 tie-break 固定 last_ts 降序再
  // sid 升序（确定性——后端序只是初值，前端重排不依赖它）。
  function cmpRows(a, b) {
    const va = rowVal(a), vb = rowVal(b);
    let c;
    if (typeof va === 'string' || typeof vb === 'string') {
      const sa = String(va), sb = String(vb);
      c = sa < sb ? -1 : sa > sb ? 1 : 0;
    } else {
      c = va < vb ? -1 : va > vb ? 1 : 0;
    }
    if (sortDesc) c = -c;
    if (c) return c;
    if (a.lastTs !== b.lastTs) return b.lastTs - a.lastTs;
    return a.key < b.key ? -1 : a.key > b.key ? 1 : 0;
  }

  // 可见行序列：过滤+排序；分组态再按组聚簇（组序=组内最优先行、组内
  // 保持排序）。**v11 折叠动态分页：折叠组整体压缩成 1 个组头逻辑行
  // （{hdr:g} 哨兵，占 1 分页名额，点击组头展开）**——用户拍板「收起的
  // 算一个会话」，较 v9「组头不占名额」更进一步；展开组推全部子行（组
  // 头视觉行不占名额：组首行处渲染组头+页首跨页补头沿用 v10）。分页
  // rowTotal/总页数随折叠状态动态重排（render 内）；「N 个会话」计数
  // 文案恒全量（分组态按 groupInfo 累计，见 render）。
  // groupInfo 出参收集各组会话数与组合计用量（组头渲染，不受折叠影响）。
  function visibleRows(groupInfo) {
    const rows = filteredRows().slice().sort(cmpRows);
    if (!grouped) return rows;
    const byGroup = new Map(); // 插入序=首次出现序=组内最优先行序
    rows.forEach(r => {
      if (!byGroup.has(r.group)) byGroup.set(r.group, []);
      byGroup.get(r.group).push(r);
    });
    const out = [];
    byGroup.forEach((rs, g) => {
      groupInfo.set(g, { count: rs.length, total: rs.reduce((s, r) => s + r.total, 0) });
      if (collapsed.has(g)) out.push({ hdr: g }); // 折叠组=1 逻辑行（组头即该行）
      else out.push.apply(out, rs);
    });
    return out;
  }

  function groupHeaderHTML(g, info) {
    const name = g ? '<span class="mono" title="' + ZB.esc(g) + '">' + ZB.esc(g) + '</span>' : '未知项目';
    return '<tr class="sess-group' + (collapsed.has(g) ? ' collapsed' : '') + '" data-group="' + ZB.esc(g) + '">' +
      '<td colspan="7"><span class="sess-g-arrow"></span>' + name +
      '<span class="sid" style="margin-left:10px">' + info.count + ' 个会话 · 合计 ' + ZB.fmt.tokensHTML(info.total) + '</span></td></tr>';
  }

  // notes 不进表（详情弹窗已有），并入行 title 提示摘要。
  function notesSummary(r) {
    return (r.notes || []).map(n => (n.type === 'problem' ? '问题：' : '亮点：') + n.text).join('\n');
  }

  function sessionRowHTML(r) {
    // v15 条7：日期列两段式——主体=最近活跃日；小字（.sid 次要色小号）=
    // 开始时刻 HH:MM（first_ts=窗口内首条请求真时刻）。跨日会话小字并入
    // 首日区间；first_ts 不可得（旧后端/旧 mock）回退纯日期区间（fail-open）。
    // 小字走 .ell 单行省略号（列宽约束），完整文本补 title 悬浮。
    const st = r.firstTs > 0 ? new Date(r.firstTs) : null;
    const hm = st && !isNaN(st.getTime())
      ? String(st.getHours()).padStart(2, '0') + ':' + String(st.getMinutes()).padStart(2, '0') : '';
    let dateSub = '';
    if (r.firstDate && r.firstDate !== r.lastDate) {
      const full = r.firstDate + (hm ? ' ' + hm : '') + '~' + r.lastDate;
      dateSub = '<div class="sid ell" title="' + ZB.esc(full) + '">' +
        ZB.esc(r.firstDate.slice(5) + (hm ? ' ' + hm : '') + '~' + r.lastDate.slice(5)) + '</div>';
    } else if (hm) {
      const full = (r.lastDate ? r.lastDate + ' ' : '') + hm + ' 开始';
      dateSub = '<div class="sid ell" title="' + ZB.esc(full) + '">' + ZB.esc(hm) + ' 开始</div>';
    }
    const models = r.models.slice(0, 2).join('、') + (r.models.length > 2 ? ' +' + (r.models.length - 2) : '');
    const tip = [r.label, notesSummary(r)].filter(Boolean).join('\n');
    const errPill = r.errors > 0
      ? anomalyPill({ type: 'tool_errors', count: r.errors, _sid: r.key }, true) : '';
    const usageSub = '输入 ' + ZB.fmt.tokens(r.in) + ' / 输出 ' + ZB.fmt.tokens(r.out);
    const lastDate = r.lastDate || '—';
    return '<tr data-sid="' + ZB.esc(r.key) + '" title="' + ZB.esc(tip) + '">' +
      '<td class="mono"><div class="ell" title="' + ZB.esc(lastDate) + '">' + ZB.esc(lastDate) + '</div>' + dateSub + '</td>' +
      '<td title="' + ZB.esc(r.directory) + '">' + (r.directory
        ? '<span class="mono projname" style="font-size:0.75rem">' + ZB.esc(dirBase(r.directory)) + '</span>'
        : '<span class="sid">未知项目</span>') + '</td>' +
      '<td><div class="sid mline" title="' + ZB.esc(tip) + '">' + ZB.esc(r.label) + '</div>' +
      '<div class="sid ell" title="' + ZB.esc(r.key) + '">' + ZB.esc(r.key) + '</div>' +
      '<div class="sid ell" title="' + ZB.esc(r.models.join('、')) + '">' + ZB.esc(models || '—') + '</div>' +
      // 导出MD：真实模式原生 <a download> 直下（文件名由服务端
      // Content-Disposition 负责）；mock 模式无 href，点击走委托弹提示层
      // （防 mock 页 404）。类复用 pill（hover 仅辉光/边框，零位移）。
      '<div><a class="pill gray click sess-export"' +
      (MOCK ? ' data-mock-export="1"' :
        ' href="/api/sessions/' + encodeURIComponent(r.key) + '/export?fmt=md" download') +
      '>导出MD</a></div></td>' +
      '<td class="num">' + ZB.fmt.tokensHTML(r.total) +
      '<div class="sid ell" title="' + ZB.esc(usageSub) + '">输入 ' + ZB.fmt.tokensHTML(r.in) + ' / 输出 ' + ZB.fmt.tokensHTML(r.out) + '</div></td>' +
      '<td class="num">' + ZB.esc(r.requests) + '</td>' +
      '<td class="num' + (r.errors > 0 ? ' warnv' : '') + '"' +
      (r.errors > 0 ? ' title="工具错误 ' + ZB.esc(r.errors) + ' 次"' : '') + '>' + ZB.esc(r.errors) +
      (errPill ? '<div>' + pillRow(errPill) + '</div>' : '<div class="sid">—</div>') + '</td>' +
      '<td class="num' + (r.errors > 0 ? ' warnv' : '') + '">' + ZB.fmt.pct(r.errorRate) + '</td></tr>';
  }

  function render() {
    if (!sessBody) return;
    // 列头方向指示：静态 thead 常驻，只切 class（▲▼ 为 CSS 三角，指示位
    // 常驻预留零位移）。
    contentEl.querySelectorAll('th[data-sort]').forEach(th => {
      const active = th.getAttribute('data-sort') === sortKey;
      th.classList.toggle('sort-desc', active && sortDesc);
      th.classList.toggle('sort-asc', active && !sortDesc);
    });
    // v15 条9：pager 挂点从 .listpager 收窄为槽 .pager-slot（分组复选框
    // 静态留在槽外同行靠后，render 重建不触及——makePager 本体零改动）。
    const pagerEl = contentEl.querySelector('.pager-slot');
    const groupInfo = new Map();
    const items = visibleRows(groupInfo);
    if (!items.length) {
      sessBody.innerHTML = '<tr><td colspan="7"><div class="empty">' + emptySVG('doc') +
        '<p>' + (errFilter
          ? '「' + ZB.esc(ZB.zh.category(errFilter)) + '」在全库范围内无对应错误会话<br>点击统计图同一柱可取消过滤'
          : '全库范围内无会话统计数据<br>数据由 zb analyze / 契约 v2 API 产出') + '</p></div></td></tr>';
      if (pagerEl) pagerEl.textContent = '';
      statusEl.textContent = errFilter ? '已按「' + ZB.zh.category(errFilter) + '」过滤 · 0 个会话' : '全库 0 个会话';
      return;
    }
    // v11 折叠动态分页（用户拍板语义）：分页按**逻辑行序列**切窗——折叠
    // 组=1 行（组头即该行，可点击展开）、展开组=全部子行（组头视觉行不
    // 占名额：组首行处渲染组头+页首跨页补头沿用 v10）。rowTotal/总页数
    // 随折叠状态动态（折叠→页数立即变少、每页真实渲染满额）；折叠/展开
    // 后 page 超界 clamp。**计数文案「N 个会话」恒全量会话数**（折叠不
    // 改口径，只有页码部分动态）。遍历完备性：折叠组行经其组头行可达
    // （组头占名额必落在某一页并被渲染），展开组子行各占名额——任意
    // 折叠组合下每个真实会话行恰好渲染一次、无死锁。
    const PER_PAGE = ZB.getPageSize(); // 会话行/页（全局 10/20 可选默认 20）
    const rowTotal = items.length; // 逻辑行数：折叠组 1 行+展开组子行（动态）
    let sessionTotal = items.length; // 计数口径恒全量会话数（分组态另行累计）
    if (grouped) {
      sessionTotal = 0;
      groupInfo.forEach(gi => { sessionTotal += gi.count; });
    }
    const totalPages = Math.max(1, Math.ceil(rowTotal / PER_PAGE));
    if (page > totalPages) page = totalPages;
    const start = (page - 1) * PER_PAGE, end = start + PER_PAGE;
    let body = '', lastGroup = null, rowIdx = 0;
    items.forEach(it => {
      const inPage = rowIdx >= start && rowIdx < end;
      rowIdx++; // 逻辑行占名额（hdr 与子行同权）
      if (it.hdr) { // 折叠组头=该组唯一逻辑行（页窗内渲染，展开入口）
        if (!inPage) return;
        body += groupHeaderHTML(it.hdr, groupInfo.get(it.hdr) || { count: 0, total: 0 });
        lastGroup = null; // 组头后重置：后续展开组首行必再补头
        return;
      }
      if (!inPage) return;
      if (grouped && it.group !== lastGroup) { // 页首组跨页也补头（重复渲染契约）
        body += groupHeaderHTML(it.group, groupInfo.get(it.group) || { count: 1, total: it.total });
        lastGroup = it.group;
      }
      body += sessionRowHTML(it);
    });
    sessBody.innerHTML = body;
    if (pagerEl) pagerEl.textContent = '';
    statusEl.textContent = sessionTotal + ' 个会话' +
      (errFilter ? ' · 已按「' + ZB.zh.category(errFilter) + '」过滤' : '') +
      (totalPages > 1 ? ' · 第 ' + page + ' / ' + totalPages + ' 页' : '');
    if (pagerEl) { // 容器存在即挂载（单页轻量 pager 保留条数选择器入口）
      pagerEl.appendChild(ZB.makePager(page, totalPages, p => {
        page = p;
        render();
        const y = contentEl.getBoundingClientRect().top + window.scrollY - 110;
        scrollToY(Math.max(0, y));
      }));
    }
  }

  // —— 交互绑定（容器级委托一次绑死，tbody innerHTML 重建不失效）——
  // 徽标点击（openSessionAnomaly）沿用 bindPillClicks；行点击委托同目标
  // 开同一弹窗——先拦 .pill.click 防双开；组头点击切换折叠。
  ZB.bindPillClicks(contentEl);
  contentEl.addEventListener('click', ev => {
    // 导出MD 链接优先拦（先于 .pill.click 通用拦截）：mock 模式弹提示层，
    // 真实模式 return 放行原生 <a download>；两种模式都不触发行点击弹窗。
    const ex = ev.target.closest('a.sess-export');
    if (ex) {
      if (ex.hasAttribute('data-mock-export')) {
        ZB.modal.open('导出MD', '<div class="empty"><p>mock 模式：仅真实 serve 提供下载。</p></div>');
      }
      return;
    }
    if (ev.target.closest('.pill.click')) return;
    const gh = ev.target.closest('tr.sess-group');
    if (gh) {
      const g = gh.getAttribute('data-group') || '';
      if (collapsed.has(g)) collapsed.delete(g); else collapsed.add(g);
      render();
      return;
    }
    const tr = ev.target.closest('tr[data-sid]');
    if (tr && tr.getAttribute('data-sid')) ZB.openSessionAnomaly(tr.getAttribute('data-sid'));
  });

  // 列头排序：首击=该键降序，再击降↔升循环；排序变化重置页码 1。
  contentEl.querySelectorAll('th[data-sort]').forEach(th => {
    th.addEventListener('click', () => {
      const k = th.getAttribute('data-sort');
      if (sortKey === k) sortDesc = !sortDesc;
      else { sortKey = k; sortDesc = true; }
      page = 1;
      render();
    });
  });

  // 分组开关：localStorage zb-sess-group 记忆（'0'=平铺；读失败默认勾选）。
  try { grouped = localStorage.getItem('zb-sess-group') !== '0'; } catch (e) { }
  if (groupChk) {
    groupChk.checked = grouped;
    groupChk.addEventListener('change', () => {
      grouped = groupChk.checked;
      try { localStorage.setItem('zb-sess-group', grouped ? '1' : '0'); } catch (e) { }
      page = 1;
      render();
    });
  }

  // —— M3 耗时排行折叠卡（静态 DOM 在 sessions.html，默认折叠）：展开懒加载
  // perf 双端点（loadPerfRank 两列独立渲染）；排行会话行点击走下方 contentEl
  // 既有 tr[data-sid] 委托开 openSessionAnomaly 弹窗（弹窗内「耗时」页签可查
  // 轮次明细）——卡在本表 contentEl 内，禁再绑卡级委托防同击双开。
  const perfCard = document.getElementById('perfrank');
  if (perfCard) {
    const perfHead = perfCard.querySelector('.perfrank-head');
    const perfBody = perfCard.querySelector('.perfrank-body');
    let perfLoaded = false;
    perfHead.addEventListener('click', () => {
      const open = perfBody.hidden;
      perfBody.hidden = !open;
      perfCard.classList.toggle('open', open);
      if (open && !perfLoaded) { perfLoaded = true; loadPerfRank(perfCard); }
    });
  }

  // 单数据源加载：/api/ops/stats?scope=session（全库口径跨日合并行）。
  // v11 T4 全量分段读：不设前端上限，有多少读多少——limit=1000/段循环
  // 拉取，收满 total 或段长<limit 即停；total 缺失（旧后端未带字段）按
  // 单次全量兜底（后端契约 limit 缺省/0=全量）。排序 LastTS↓→Total↓→
  // Key↑ 跨段稳定，段间统计快照漂移窗口极小（残留风险见计划文件，不
  // 引入 cursor 复杂度）；段间状态行轻量更新（多段加载进度可见）。
  const SESS_FETCH_LIMIT = 1000; // 分段拉取每段行数（后端 limit 契约）
  async function fetchAllSessions() {
    let rows = [], offset = 0, firstData = null;
    for (;;) {
      // 网络层 reject 就地兜住（ZB.settle 只兜 r.json 解析失败）：归一为
      // fail 返回走 load 既有失败分支——否则多段循环中途断网=unhandled
      // rejection、已收段全丢；fail-fast 不续传，下次进页整段重拉。
      let r;
      try {
        r = await ZB.api.get('/api/ops/stats?scope=session&limit=' + SESS_FETCH_LIMIT + '&offset=' + offset);
      } catch (e) {
        return { fail: true, code: 'network', data: { error: String((e && e.message) || e) } };
      }
      if (!r.ok || !r.data) return { fail: true, code: r.code, data: r.data };
      if (!firstData) firstData = r.data; // window 等段外字段取首段
      const seg = r.data.rows || [];
      rows = rows.concat(seg);
      statusEl.textContent = '加载中… 已加载 ' + rows.length + ' 行';
      if (typeof r.data.total !== 'number') break; // 旧后端：单次全量兜底
      if (rows.length >= r.data.total || seg.length < SESS_FETCH_LIMIT) break;
      offset += SESS_FETCH_LIMIT;
    }
    return { fail: false, rows: rows, window: firstData ? firstData.window : '' };
  }
  function load() {
    if (!sessBody) return;
    statusEl.textContent = '加载中…';
    sessBody.innerHTML = '<tr><td colspan="7"><div class="skeleton" style="height:180px"></div></td></tr>';
    fetchAllSessions().then(res => {
      if (res.fail) {
        statusEl.textContent = '';
        sessBody.innerHTML = '<tr><td colspan="7"><div class="empty"><p>会话列表加载失败（' + res.code + '）：' +
          ZB.esc(res.data && res.data.error ? res.data.error : '请求失败') + '</p></div></td></tr>';
        return;
      }
      // v10 透明度：全库起点查询失败时后端 fail-open 回退近 30 天（window 字段
      // 标注），口径说明行同步改写——静默降级会让用户误把 30 天当全库。
      if (res.window && res.window !== 'full') {
        const note = document.querySelector('.gs-note');
        if (note) note.textContent = '错误统计为全库口径 · 会话列表当前为回退窗口（' + ZB.esc(res.window) + '），详见服务端日志';
      }
      allRows = (res.rows || []).map(x => ({
        key: x.key, label: x.label || x.key, group: x.directory || '',
        directory: x.directory || '', models: x.models || [],
        firstDate: x.first_date || '', lastDate: x.last_date || '', lastTs: x.last_ts || 0,
        firstTs: x.first_ts || 0, // v15 条7：窗口内首条请求时刻（日期列时间小字）
        requests: x.requests, in: x.in, out: x.out,
        total: x.total || ((x.in || 0) + (x.out || 0)),
        errors: x.errors, errorRate: x.error_rate || 0, notes: x.notes || []
      }));
      page = 1;
      render();
    }).catch(e => {
      statusEl.textContent = '请求失败: ' + e;
      sessBody.textContent = '';
    });
  }

  // —— 页顶全库错误统计图（v3 P4 → T3 ECharts 横向柱）：/api/errors/
  //    summary 十类聚合降序，Y=分类（中文名主行+英文码副行）、X=count，
  //    色循环 --chart-1..6；点击柱过滤当日列表（宽匹配口径见
  //    filteredRows 注释），再点同一柱取消；拉取失败 fail-open 空卡不阻断。 ——
  const errChartEl = document.getElementById('errchart');
  let errChart = null; // 惰性 init：数据到位 + await animOK 后 init 一次；此后点柱只 setOption 刷选中态
  let errChartObs = null; // ResizeObserver：容器尺寸变化跟随 resize；errChartFail 时 disconnect
  if (errChartEl) {
    errChartEl.innerHTML = '<div class="card"><div class="skeleton" style="height:110px"></div></div>';
    ZB.api.get('/api/errors/summary').then(r => {
      if (!r.ok || !r.data) {
        errChartEl.innerHTML = '<div class="card"><div class="empty" style="padding:16px"><p>全库错误统计暂不可用</p></div></div>';
        return;
      }
      errCats = r.data.categories || [];
      renderErrChart();
    }).catch(() => {
      errChartEl.innerHTML = '<div class="card"><div class="empty" style="padding:16px"><p>全库错误统计暂不可用</p></div></div>';
    });
    window.addEventListener('resize', () => { if (errChart) errChart.resize(); });
    // T1b 切主题重渲注册：errCats 闭包数据就地 setOption（renderErrChart
    // 既有入口，含空态/未 init 守卫）。
    ZB._paletteRerenders.push(() => renderErrChart());
  }

  // 容器高度随类目数与字号档位：10 类 md 档=10*44+24=464px（与原口径同），
  // lg 档按 zoomFactor 等比放大；类目/档位变化后 renderErrChart 就地更新。
  function errChartHeight() {
    return Math.max(150, Math.round(errCats.length * 44 * Math.max(1, ZB.zoomFactor())) + 24);
  }

  // 空态/降级：innerHTML 覆盖 canvas 前先 dispose（实例残留会让重新
  // init 报 "already initialized"）；ResizeObserver 一并断开防泄漏。
  function errChartFail(msgHTML) {
    if (errChartObs) { errChartObs.disconnect(); errChartObs = null; }
    if (errChart) { errChart.dispose(); errChart = null; }
    errChartEl.innerHTML = '<div class="card"><div class="empty" style="padding:16px"><p>' + msgHTML + '</p></div></div>';
  }

  // 数据 → option（纯函数）。类目=英文码（点击按 dataIndex 回映射可靠），
  // 中文名走 axisLabel rich 两行呈现（原 .errlabel 中英对照契约）。
  // rich text 非 HTML 上下文（不进 innerHTML，无注入面），axisLabel 不 esc；
  // tooltip 是 HTML 上下文，名字/码一律 esc（「tip 即安全 HTML」契约）。
  function errChartOption() {
    const cats = errCats;
    const total = cats.reduce((a, c) => a + (c.count || 0), 0);
    const activeIdx = cats.findIndex(c => c.category === errFilter);
    const fmtDay = ms => {
      const d = new Date(ms);
      return d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0');
    };
    const base = ZB.chartOpts();
    return Object.assign(base, {
      // v5 遮挡审计：containLabel 自适应左侧类目两行（中/英）宽与底部数值
      // 轴标签（原 168 手工预留按最长类目估宽，缩放档位下有裁字风险）；
      // right 留白随字号档位缩放——柱右数值标签（series label）不在
      // containLabel 范围内，md 档 96px（12*8），lg 档等比放大防截断。
      grid: { left: 12, right: Math.max(96, Math.ceil(ZB.fsz(12) * 8)), top: 10, bottom: 6, containLabel: true },
      tooltip: Object.assign(base.tooltip, {
        trigger: 'item',
        formatter: p => {
          const c = cats[p.dataIndex] || {};
          const pct = total ? ((c.count || 0) / total * 100) : 0;
          return '<div class="tip-date">' + ZB.esc(ZB.zh.category(c.category)) + ' · ' + ZB.esc(c.category) + '</div>' +
            '<div class="kv"><i class="dot d-total"></i><span class="k">出现次数</span><b class="v v-total">' + ZB.fmt.num(c.count || 0) + '</b></div>' +
            '<div class="kv"><i class="dot d-in"></i><span class="k">占比</span><b class="v v-in">' + pct.toFixed(1) + '%</b></div>' +
            (c.last_seen ? '<div class="kv"><i class="dot d-warn"></i><span class="k">最近出现</span><b class="v v-warn">' + ZB.esc(fmtDay(c.last_seen)) + '</b></div>' : '') +
            '<div class="kv"><i class="dot d-cache"></i><span class="k">点击' + (activeIdx === p.dataIndex ? '取消' : '只看') + '含错误的会话</span></div>';
        }
      }),
      xAxis: {
        type: 'value', minInterval: 1,
        splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
        axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), formatter: v => ZB.fmt.num(v) }
      },
      yAxis: {
        type: 'category', data: cats.map(c => c.category),
        inverse: true, // 数据降序 + inverse：count 最大者在顶部（原行序契约）
        axisTick: { show: false },
        axisLine: { lineStyle: { color: ZB.rgba('edge', .25) } },
        axisLabel: {
          fontSize: ZB.fsz(12),
          // v15 条2：中英对照改单行混排（原 \n 双行「一大一小」叠置）——
          // 中文主体 + 同行尾部小字英文码，rich en 左垫 4px 分隔。
          formatter: v => '{zh|' + ZB.zh.category(v) + '} {en|' + v + '}',
          rich: {
            zh: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12.5) },
            en: { color: ZB.PALETTE.inkDim, fontSize: ZB.fsz(10.5), padding: [0, 0, 0, 4] }
          }
        }
      },
      series: [{
        type: 'bar', barMaxWidth: 14, cursor: 'pointer',
        // 选中态：选中柱全亮青、其余柱降透明（聚焦语义，替代原 .errrow.active）
        data: cats.map((c, i) => ({
          value: c.count || 0,
          itemStyle: {
            color: activeIdx < 0
              ? chartColor(i % 6)
              : (i === activeIdx ? ZB.PALETTE.cyan : ZB.rgba('slateDeep', .35)),
            borderRadius: [0, 6, 6, 0]
          }
        })),
        // 柱右数值标签：count 主 + 占比小字（原 .errcount 契约）
        label: {
          show: true, position: 'right', color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12),
          fontFamily: 'ui-monospace, Consolas, monospace',
          formatter: p => '{n|' + ZB.fmt.num(p.value) + '} {p|' +
            (total ? (cats[p.dataIndex].count / total * 100).toFixed(1) : '0.0') + '%}',
          rich: {
            n: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12), fontFamily: 'ui-monospace, Consolas, monospace' },
            p: { color: ZB.PALETTE.inkDim, fontSize: ZB.fsz(10.5), fontFamily: 'ui-monospace, Consolas, monospace' }
          }
        }
      }]
    });
  }

  function renderErrChart() {
    if (!errChartEl) return;
    if (!errCats.length) { errChartFail('全库暂无工具错误记录'); return; }
    if (!window.echarts) { errChartFail('ECharts 加载失败，错误统计不可用'); return; }
    // 卡 DOM（含图表容器）只物化一次：innerHTML 重建会换 DOM 节点使实例
    // 悬空——此后刷新只 setOption（容器常驻，echarts 实例不丢）。容器
    // 高度按类目数×字号档位显式设定（echarts init 需确定尺寸；页面顶部
    // 天然可见），类目/档位变化时就地更新高度并 resize。
    const h = errChartHeight();
    let box = errChartEl.querySelector('.errchart-ech');
    if (!errChartEl.querySelector('.errchart-card')) {
      errChartEl.innerHTML = '<div class="card errchart-card">' +
        '<div class="cardtitle">全库错误统计 · 点击柱过滤会话表（宽匹配：含错误的会话）</div>' +
        '<div class="errchart-ech" style="height:' + h + 'px"></div></div>';
      box = errChartEl.querySelector('.errchart-ech');
    } else if (box && box.style.height !== h + 'px') {
      box.style.height = h + 'px';
      if (errChart) errChart.resize();
    }
    if (errChart) { errChart.setOption(errChartOption(), true); return; }
    ZB.animOK.then(() => {
      if (errChart) { errChart.setOption(errChartOption(), true); return; }
      const echBox = errChartEl.querySelector('.errchart-ech');
      if (!echBox) return;
      errChart = echarts.init(echBox);
      // 点击柱 = 过滤/取消（原 errrow 点击行为；宽匹配过滤口径在 filteredRows）
      errChart.on('click', p => {
        const c = errCats[p.dataIndex];
        if (!c) return;
        errFilter = (errFilter === c.category) ? '' : c.category; // 再点同一柱取消
        page = 1;
        renderErrChart();
        render();
      });
      errChart.setOption(errChartOption());
      // 容器尺寸变化（类目/字号/布局变化）跟随 resize；能力守卫防旧环境报错。
      if (typeof ResizeObserver === 'function' && !errChartObs) {
        errChartObs = new ResizeObserver(() => { if (errChart) errChart.resize(); });
        errChartObs.observe(echBox);
      }
    });
  }

  // v10：全库窗口（后端口径，起点=ZCode db 最早请求日），无日期导航——
  // 初始化即拉合并表。
  load();
};

// ------------------------- review（统计/整理任务） -------------------------
// ops 双任务元数据（名字与 Go 侧 ops.TaskIntegrate/TaskTune 一致）：
// integrate=每日整理（candidate 审核+会话审查报告）、tune=每日调优
// （全库统计→自动调优 agents/skills，改前快照备份）。
const OPS_TASKS = {
  integrate: { label: '每日整理', desc: '审核待入库候选 + 会话审查报告（导出→分析→报告→优化点落盘）' },
  tune: { label: '每日调优', desc: '全库统计→自动调优 agents/skills，改前快照备份（backup/tune-<时间戳>/）' }
};

// settings 页（settings.js）复用同一任务元数据（标签/说明）。
ZB.OPS_TASKS = OPS_TASKS;

// 原「定时任务设置」浮窗（schedTasks/scheduleHTML/bindSchedule/
// loadScheduleInto/loadSearchKeysInto/ZB.openSettings）已迁 settings.js
// （2026-11-29 M3/M4：内嵌化为 /settings 页 #schedule/#agent/#search 三区，
// 容器由 ZB.modal 换为页面卡片；每次渲染后重挂绑定的纪律随迁保留）。

// ============================================================
// 5c. 主题切换（T1a 七档：auto/night/forest/plum/day/paper/sky）
// ============================================================
// 契约：localStorage 键 zb-theme 存档位（auto 或六套实名，非法回退 auto）；
// html[data-theme] 落解析后的实名（auto → 按 prefers-color-scheme 取
// night/day），主题变体块全量令牌在 theme.css（缺省无属性=night 默认）。
// 页面首次渲染前的属性由各页 head 内联防闪脚本设置，本模块只在交互时
// 覆写。切档联动（T1b）：写属性后 refreshPalette 重读令牌 +
// rerenderCharts 重渲已挂图表（注册表收纳各页既有 setOption 入口，
// mock 模式同链路——mock 只劫持 API 层，渲染链与本页无异）。
// localStorage 读写 try 包裹（隐私模式抛异常不炸交互，zb-zoom 同款纪律）。
const THEME_KEYS = ['night', 'forest', 'plum', 'day', 'paper', 'sky'];
const THEME_NAMES = {
  auto: '自动', night: '深空夜', forest: '墨渊绿', plum: '绛紫夜',
  day: '晨曦白', paper: '暖米纸', sky: '淡青空'
};
function themeSaved() {
  try { const v = localStorage.getItem('zb-theme'); return v === null ? 'auto' : v; }
  catch (e) { return 'auto'; }
}
function themeResolve(mode) {
  // 与四页 head 防闪脚本同款口径：light 显式命中才 day，dark/no-preference
  // 一律 night（no-preference 下两处旧口径分歧——防闪 night、此处 day，
  // 统一为 night 与默认主题一致）。
  const mq = window.matchMedia && window.matchMedia('(prefers-color-scheme: light)');
  if (mode === 'auto') return (mq && mq.matches) ? 'day' : 'night';
  return THEME_KEYS.indexOf(mode) >= 0 ? mode : 'night';
}
ZB.applyTheme = function (mode) {
  const m = (mode === 'auto' || THEME_KEYS.indexOf(mode) >= 0) ? mode : 'auto';
  ZB._themeMode = m;
  try { localStorage.setItem('zb-theme', m); } catch (e) { /* 持久化失败不影响当次会话 */ }
  document.documentElement.dataset.theme = themeResolve(m);
  ZB.refreshPalette(); // T1b：令牌重读（图表色禁字面量回退，领域致命项 4）
  ZB.rerenderCharts(); // 已挂图表按新 PALETTE 就地 setOption 重渲
};
// settings 页（settings.js）复用同一主题元数据：七档键与中文名单一事实源。
ZB.themeKeys = THEME_KEYS;
ZB.themeNames = THEME_NAMES;
// auto 档实时跟随系统（模块级一次挂载；旧 Safari 无 addEventListener 走 addListener）
(function () {
  const mq = window.matchMedia && window.matchMedia('(prefers-color-scheme: light)');
  if (!mq) return;
  const onChange = () => { if ((ZB._themeMode || themeSaved()) === 'auto') ZB.applyTheme('auto'); };
  if (mq.addEventListener) mq.addEventListener('change', onChange);
  else if (mq.addListener) mq.addListener(onChange);
})();
ZB._themeMode = themeSaved();
// 主题浮窗：7 张预览卡（名称+背景/高亮双色样条；样条色快照在 theme.css 的
// .theme-card[data-theme] 规则——CSS 单一事实源，本函数只产结构）。点击即
// 应用并重标 active（不关浮窗，便于连看多套效果）。
ZB.openThemePicker = function () {
  const cur = ZB._themeMode || 'auto';
  const cards = ['auto'].concat(THEME_KEYS).map(k =>
    '<button type="button" class="theme-card' + (k === cur ? ' active' : '') + '" data-theme="' + k + '">' +
    '<span class="theme-swatches"><i class="sw-bg"></i><i class="sw-hi"></i></span>' +
    '<span class="theme-name">' + THEME_NAMES[k] + '</span>' +
    '<span class="theme-sub">' + (k === 'auto' ? '跟随系统' : '　') + '</span></button>').join('');
  const bodyEl = ZB.modal.open('界面主题', '<div class="theme-grid">' + cards + '</div>');
  bodyEl.querySelectorAll('.theme-card').forEach(btn => {
    btn.addEventListener('click', () => {
      ZB.applyTheme(btn.getAttribute('data-theme'));
      bodyEl.querySelectorAll('.theme-card').forEach(b => b.classList.toggle('active', b === btn));
    });
  });
};

pages.review = function () {
  const scopeTabs = document.getElementById('scopetabs');
  const statsEl = document.getElementById('stats-content');
  const reportListEl = document.getElementById('report-list');
  const reportTabsEl = document.getElementById('reporttabs');
  let scope = 'day';

  // —— 统计页一级分组 tab（2026-09-22）：围栏配置/数据统计/整理调优三组，
  //    卡片 data-rgroup 标注，切换只 class 切 display——DOM 常驻禁重建
  //    （trend/perf echarts 实例与报告 iframe 随 render 重建清空的 v3
  //    教训）。选择记 localStorage（zb-sess-group 同范式），读值非法回落
  //    g1。切到 g2 对 trend/perf 实例 resize()：g1 默认下两卡 display:none
  //    期间惰性 init 得 0 尺寸画布，恢复可见后必须 resize 重读容器尺寸
  //    （实例经 ZB._rcharts 引用——trend/perf 块 init/dispose 时同步维护）。 ——
  ZB._rcharts = { trend: null, perf: null };
  const rgroupTabsEl = document.getElementById('rgrouptabs');
  if (rgroupTabsEl) {
    const rcards = document.querySelectorAll('.card[data-rgroup]');
    let rgroup = 'g1';
    try {
      const saved = localStorage.getItem('zb-review-group');
      if (saved === 'g1' || saved === 'g2' || saved === 'g3') rgroup = saved;
    } catch (e) { /* localStorage 不可用（隐私模式等）回落默认组 */ }
    function applyRGroup(g) {
      rcards.forEach(c => c.classList.toggle('rg-hidden', c.getAttribute('data-rgroup') !== g));
      rgroupTabsEl.querySelectorAll('button').forEach(b =>
        b.classList.toggle('active', b.getAttribute('data-rgroup') === g));
    }
    applyRGroup(rgroup); // 页面加载即应用（持久化组先于图表惰性 init 生效）
    rgroupTabsEl.addEventListener('click', ev => {
      const btn = ev.target.closest('button[data-rgroup]');
      if (!btn) return;
      rgroup = btn.getAttribute('data-rgroup');
      try { localStorage.setItem('zb-review-group', rgroup); } catch (e) { /* 存不进只丢持久化，不阻断切换 */ }
      applyRGroup(rgroup);
      if (rgroup === 'g2') { // 0 尺寸画布防御：恢复可见后重读容器尺寸
        if (ZB._rcharts.trend) ZB._rcharts.trend.resize();
        if (ZB._rcharts.perf) ZB._rcharts.perf.resize();
      }
    });
  }

  // —— 围栏卡（B1 拦截统计 → B2 扩「围栏」区）：GET /api/guard/hits 只读
  //    聚合（guard-hits.jsonl 的 PreToolUse deny/ask + PostToolUse hint
  //    留痕）；7/30 天档；命令列截 80 rune、项目列短路径；ask=琥珀、
  //    deny=红、hint=青（恰时注入）；空数据「暂无拦截记录」。 ——
  const guardEl = document.getElementById('guard-content');
  const guardDaysEl = document.getElementById('guarddays');
  let guardDays = 7, guardSeq = 0;

  function guardShortProject(p) { // 纯 basename（2026-09-22 用户反馈去 …/ 前缀；F:\ 与 /f/ 双形态同吃——split 按 [\\/]+ 全切）；全路径在 td title
    const parts = String(p || '').split(/[\\/]+/).filter(Boolean);
    return parts.length ? parts[parts.length - 1] : '—';
  }
  function guardTruncRunes(s, n) { // rune 安全截断（中文/emoji 不撕裂字节）
    const arr = Array.from(String(s || ''));
    return arr.length <= n ? arr.join('') : arr.slice(0, n).join('') + '…';
  }
  function guardTime(ts) { // RFC3339 → 本地 MM-DD HH:MM（秒级噪音不展示）
    const d = new Date(ts);
    if (isNaN(d.getTime())) return String(ts || '');
    const p2 = n => String(n).padStart(2, '0');
    return p2(d.getMonth() + 1) + '-' + p2(d.getDate()) + ' ' + p2(d.getHours()) + ':' + p2(d.getMinutes());
  }
  // 分页态：recent 全量缓存在闭包外（翻页只切窗口不重拉；切档/重开由
  // loadGuardHits 重拉后重置）。后端 recent 截 50 条，全量渲染过长需分页。
  let guardHitsData = null;
  let guardHitsPage = 1;
  function renderGuardHits() {
    const data = guardHitsData;
    if (!data || !(data.total > 0)) {
      guardEl.innerHTML = '<div class="empty">' + emptySVG('chart') + '<p>暂无拦截记录</p></div>';
      return;
    }
    const pills = (data.by_rule || []).map(x =>
      '<span class="pill gray">' + ZB.esc(x.rule || '?') + ' ' + ZB.esc(x.count) + ' 次</span>').join(' ');
    const per = ZB.getPageSize(); // 全局每页条数（pager 内可选 10/20）
    const totalPages = Math.max(1, Math.ceil((data.recent || []).length / per));
    if (guardHitsPage > totalPages) guardHitsPage = totalPages;
    const rows = (data.recent || []).slice((guardHitsPage - 1) * per, guardHitsPage * per).map(raw => {
      let h = null;
      try { h = JSON.parse(raw); } catch (e) { return ''; } // 后端已滤坏行，前端防御双保险
      // action→pill：deny=红 / hint=青 / allow=绿（白名单放行留痕，T2）/
      // 其余（ask 及未知值）回退琥珀——未知 action 原样文本展示不炸。
      const deny = h.action === 'deny', hint = h.action === 'hint', allow = h.action === 'allow';
      const pillCls = deny ? 'red' : (hint ? 'cyan' : (allow ? 'green' : 'orange'));
      const fullCmd = h.cmd || (h.paths || []).join(' ');
      return '<tr><td class="mono" style="font-size:0.75rem;white-space:nowrap">' + ZB.esc(guardTime(h.ts)) + '</td>' +
        '<td>' + ZB.esc(h.rule || '?') + '</td>' +
        '<td><span class="pill ' + pillCls + '">' + ZB.esc(ZB.zh.guardAction(h.action) || '?') + '</span></td>' +
        '<td title="' + ZB.esc(fullCmd) + '">' + ZB.esc(guardTruncRunes(fullCmd, 80)) + '</td>' +
        '<td title="' + ZB.esc(h.project || '') + '">' + ZB.esc(guardShortProject(h.project)) + '</td></tr>';
    }).join('');
    guardEl.innerHTML =
      '<div style="display:flex;gap:26px;align-items:flex-start;flex-wrap:wrap;margin:2px 0 12px">' +
      '<div class="stat"><div class="lbl">窗口拦截总数</div><div class="val">' + ZB.esc(data.total) + '</div></div>' +
      '<div style="flex:1;min-width:260px"><div class="lbl" style="color:var(--ink-2);font-size:0.78125rem">规则分布</div>' +
      '<div class="pillrow" style="max-width:none;margin-top:6px">' + (pills || '<span class="sid">—</span>') + '</div></div>' +
      '</div>' +
      '<div class="tablewrap"><table>' +
      '<thead><tr><th>时间</th><th>规则</th><th>动作</th><th>命令</th><th>项目</th></tr></thead>' +
      '<tbody>' + (rows || '<tr><td colspan="5" class="sid">—</td></tr>') + '</tbody></table></div>';
    guardEl.appendChild(ZB.makePager(guardHitsPage, totalPages, p => { // 无条件挂载：单页轻量 pager 保留条数选择器入口
      guardHitsPage = p;
      renderGuardHits();
      const y = guardEl.getBoundingClientRect().top + window.scrollY - 110;
      scrollToY(Math.max(0, y));
    }));
  }
  function loadGuardHits() {
    const seq = ++guardSeq; // 竞态守卫（trendSeq 同款）：快速切档丢旧响应
    guardEl.innerHTML = '<div class="skeleton" style="height:120px"></div>';
    ZB.api.get('/api/guard/hits?days=' + guardDays).then(r => {
      if (seq !== guardSeq) return;
      if (!r.ok) {
        guardEl.innerHTML = '<div class="empty"><p>拦截数据加载失败（' + r.code + '）：' +
          ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>';
        return;
      }
      guardHitsData = r.data;
      guardHitsPage = 1; // 切档重拉：页码重置（recent 长度可能变化）
      renderGuardHits();
    }).catch(e => {
      if (seq !== guardSeq) return;
      guardEl.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>';
    });
  }
  guardDaysEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-days]');
    if (!btn) return;
    guardDays = btn.getAttribute('data-days');
    guardDaysEl.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
    loadGuardHits();
  });

  // —— 规则管理 + 路径白名单子区（2026-11-29 M4）：已迁 settings.js
  //    （/settings#guard，渲染/绑定见 renderGuardRules/initGuardSettings）；
  //    本页只保留上方拦截统计（guard-content）。 ——

  // —— 统计视图（/api/ops/stats?scope=day|all；session 视图 v7 迁
  //    /sessions「会话统计」卡，本页不再支持 session scope）——
  function statsVM(data) {
    return (data.rows || []).map(r => ({
      key: r.key, label: r.label || r.key, sessions: r.sessions, requests: r.requests,
      in: r.in, out: r.out, cacheRead: r.cache_read, total: r.total || (r.in + r.out),
      errors: r.errors, errorRate: r.error_rate || 0, notes: r.notes || []
    }));
  }
  function renderStats(data) {
    const rows = statsVM(data);
    if (!rows.length) {
      statsEl.innerHTML = '<div class="empty">' + emptySVG('chart') + '<p>该视图暂无统计数据</p></div>';
      return;
    }
    const head = scope === 'day' ? '日期' : '范围';
    const body = rows.map(r => {
      const notes = r.notes.map(n =>
        '<div class="' + (n.type === 'problem' ? 'pill red' : 'pill green') + '" style="white-space:normal">' +
        ZB.esc(n.type === 'problem' ? '问题' : '亮点') + '：' + ZB.esc(n.text) + '</div>').join(' ');
      return '<tr><td>' + ZB.esc(r.label) + '<div class="sid">' + ZB.esc(r.key) + '</div></td>' +
        '<td class="num">' + ZB.esc(r.sessions) + '</td>' +
        '<td class="num">' + ZB.esc(r.requests) + '</td>' +
        '<td class="num">' + ZB.fmt.tokensHTML(r.total) + '<div class="sid">输入 ' + ZB.fmt.tokensHTML(r.in) + ' / 输出 ' + ZB.fmt.tokensHTML(r.out) + '</div></td>' +
        '<td class="num' + (r.errors > 0 ? ' warnv' : '') + '">' + ZB.esc(r.errors) +
        '<div class="sid' + (r.errors > 0 ? ' c-warn' : '') + '">' + ZB.fmt.pct(r.errorRate) + '</div></td>' +
        '<td style="min-width:200px">' + (notes || '<span class="sid">—</span>') + '</td></tr>';
    }).join('');
    statsEl.innerHTML = '<div class="tablewrap"><table>' +
      '<thead><tr><th>' + head + '</th><th class="num">会话</th><th class="num">请求</th><th class="num">token 数</th><th class="num">错误</th><th>结论</th></tr></thead>' +
      '<tbody>' + body + '</tbody></table></div>';
  }
  function loadStats() {
    statsEl.innerHTML = '<div class="skeleton" style="height:180px"></div>';
    ZB.api.get('/api/ops/stats?scope=' + scope).then(r => {
      if (!r.ok) {
        statsEl.innerHTML = '<div class="empty"><p>统计加载失败（' + r.code + '）：' +
          ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>';
        return;
      }
      renderStats(r.data);
    }).catch(e => {
      statsEl.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>';
    });
  }
  scopeTabs.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-scope]');
    if (!btn) return;
    scope = btn.getAttribute('data-scope');
    scopeTabs.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
    loadStats();
  });

  // —— 异常趋势卡（v5：usage 页引入→sessions 中转→落位本「统计」页）：
  //    三档范围 tab（7/30/0=全部）。v5 曾拆「数量/占比」双视图 tab（用户
  //    反馈禁双 Y 轴：错误数与比率是不同数字体系不混轴），**v15 用户主动
  //    反转该决策**——单图双 yAxis 合并（左=数量整数轴、右=占比百分比轴
  //    同屏同显），tab 退役（review.html DOM 已删）。卡在 #stats-content
  //    外静态存在（renderStats 重建 #stats-content innerHTML，放内部
  //    echarts 实例会随每次统计刷新丢失）。echarts 未加载（脚本被墙/静态
  //    404）时整卡静默降级为提示，不阻断下方统计/报告区。 ——
  const trendCardEl = document.getElementById('trend-card');
  const trendBtnsEl = document.getElementById('trendbtns');
  const trendBodyEl = document.getElementById('trendchart');
  let trendDays = 7;     // 7 | 30 | 0（0=全部；API 契约 days∈{7,30,0}）
  let trendChart = null; // 惰性 init：首份数据到达 + await animOK 后 init 一次；此后切档只 setOption
  let trendSeq = 0;      // 竞态守卫（v4.5）：请求版本号——快速切档时旧响应按序号丢弃
  let trendLast = null;  // 最近一次成功数据（切主题重渲就地 setOption 用，不重拉）

  if (trendCardEl && trendBodyEl && trendBtnsEl && window.echarts) {
    // 事件竖虚线（两视图共用；v4.5 的 insideEnd 斜排+相邻错档逻辑原样保留）。
    // 相邻事件（间隔≤3 天）标签交替错档 distance（8/30px），竖向错开——
    // 斜排后仍可能交叠的密集场景（7 天档右端 09-10/11/12 三线）。
    function trendMarkData(dates) {
      let prevEvDate = null, evFlip = false;
      return ZB.TREND_EVENTS
        .filter(ev => dates.indexOf(ev.date) >= 0) // 窗口外事件日期过滤
        .map(ev => {
          if (prevEvDate) {
            const gap = (Date.parse(ev.date) - Date.parse(prevEvDate)) / 86400000;
            evFlip = gap <= 3 ? !evFlip : false;
          }
          prevEvDate = ev.date;
          return {
            xAxis: ev.date,
            lineStyle: { color: ZB.PALETTE.inkDim, type: 'dashed', width: 1, opacity: .75 },
            label: {
              // 回调化（v4.5）：返回 esc 后常量文案——字符串 formatter 会被
              // echarts 按 {name} 模板语法解释，函数彻底消除该解析路径。
              // insideEnd+斜排（v4.5 迭代内修补）：'end' 在 grid 外顶端与图例同高相撞
              //（7 天档右端 09-10/11/12 三线水平叠压）；insideEnd 收进 grid
              // 内侧顶端，斜排后相邻标签起点错开、不再撞图例。
              // 深色半透明底（v5 二轮，vision 实证斜排标签压折线不可读）：
              // 底+圆角+内边距成「药丸」标签，数量/占比两视图统一生效。
              formatter: () => ZB.esc(ev.label),
              position: 'insideEnd',
              rotate: 20,
              distance: evFlip ? 30 : 8,
              fontSize: ZB.fsz(10),
              color: ZB.PALETTE.ink2,
              backgroundColor: ZB.rgba('glassDeep', .82),
              borderRadius: 3,
              padding: [2, 6],
              textBorderColor: ZB.rgba('glass', .9), // 描边底防与折线叠字（与底色叠加双保险）
              textBorderWidth: 3
            }
          };
        });
    }

    // 数据 → option（纯函数）。v5 曾按 view 拆「数量/占比」双视图单轴，
    // v15 用户主动反转该决策：单图双 yAxis——左轴错误数/自愈数（整数）、
    // 右轴占比（0-1 值域 formatter 百分比，显示 0-100% 固定），四系列同屏。
    // tooltip formatter 闭包回查原始行：healed/requests 不在 series 数据里，
    // 按 params[0].dataIndex 取。输出遵守「tip 即安全 HTML」契约：
    // 日期 esc；数值经 fmt.num/pct 为纯数字无注入面。
    function trendOption(data) {
      let rows = data.days || [];
      if (trendDays === 0 && rows.length) {
        // 全部档补零值骨架日：ZCode db 30 天滚动保留，早于数据起点的事件
        // （明细已不可考、事件日期可考证）prepend 全 0 日，让事件线仍可画
        // 在图左侧 0 值平台——否则老节点随数据滚出保留期从全部档消失
        // （2026-10-18 实证：库起点 09-18，五条 8~9 月初事件全部不可画）。
        const have = new Set(rows.map(r => r.date));
        const pre = ZB.TREND_EVENTS
          .filter(ev => ev.date < rows[0].date && !have.has(ev.date))
          .map(ev => ({ date: ev.date, errors: 0, healed: 0, requests: 0, error_rate: 0, heal_rate: 0 }));
        if (pre.length) rows = pre.concat(rows);
      }
      const dates = rows.map(r => r.date);
      const errs = rows.map(r => Number(r.errors) || 0);
      const heals = rows.map(r => Number(r.healed) || 0);
      const rates = rows.map(r => Number(r.error_rate) || 0);
      const healRates = rows.map(r => Number(r.heal_rate) || 0);
      const markData = trendMarkData(dates);
      const base = ZB.chartOpts();
      // 事件竖虚线挂左轴首系列：图例隐藏首系列时事件线随之隐藏
      // （markLine 无全局层；加独立透明系列会多出图例项，弃）。
      const markLine = { silent: true, symbol: ['none', 'none'], animation: false, data: markData };
      return Object.assign(base, {
        // v15 条4：boundaryGap:false 下首尾 x label 半宽溢出绘图区
        // （containLabel 只把 label 整体计入 grid，类目轴端点居中 label 的
        // 左/右半宽仍在 grid 外）——left/right 额外补白让首尾 MM-DD 内缩。
        grid: { left: 34, right: 38, top: 36, bottom: 6, containLabel: true },
        legend: {
          top: 0, right: 0, type: 'scroll',
          icon: 'roundRect', itemWidth: 14, itemHeight: 4,
          textStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12) },
          data: ['错误数量', '自愈数', '占请求比例', '自愈比例'] // 可点击隐藏系列
        },
        tooltip: Object.assign(base.tooltip, {
          trigger: 'axis',
          axisPointer: { type: 'line', lineStyle: { color: ZB.rgba('slate', .4) } },
          // tooltip 全字段列出（双轴合并后信息不丢）
          formatter: params => {
            if (!params || !params.length) return '';
            const r = rows[params[0].dataIndex] || {};
            return '<div class="tip-date">' + ZB.esc(r.date) + '</div>' +
              '<div class="kv"><i class="dot d-err"></i><span class="k">错误</span><b class="v v-total">' + ZB.fmt.num(r.errors) + '</b></div>' +
              '<div class="kv"><i class="dot d-heal"></i><span class="k">自愈</span><b class="v v-total">' + ZB.fmt.num(r.healed) + '</b></div>' +
              '<div class="kv"><i class="dot d-total"></i><span class="k">请求总数</span><b class="v v-total">' + ZB.fmt.num(r.requests) + '</b></div>' +
              '<div class="kv"><i class="dot d-rate"></i><span class="k">占请求比例</span><b class="v v-warn">' + ZB.fmt.pct(r.error_rate) + '</b></div>' +
              '<div class="kv"><i class="dot d-heal"></i><span class="k">自愈比例</span><b class="v v-in">' + ZB.fmt.pct(r.heal_rate) + '</b></div>';
          }
        }),
        xAxis: {
          type: 'category',
          data: dates,
          boundaryGap: false,
          axisTick: { show: false },
          axisLine: { lineStyle: { color: ZB.rgba('edge', .25) } },
          axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => String(v).slice(5) } // MM-DD
        },
        yAxis: [
          {
            type: 'value',
            name: '错误数',
            nameTextStyle: { color: ZB.PALETTE.err, fontSize: ZB.fsz(11), align: 'right' },
            minInterval: 1, // 错误/自愈数为整数（左轴）
            splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
            axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true }
          },
          {
            type: 'value',
            name: '占比(%)',
            nameTextStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), align: 'right' },
            min: 0, max: 1, // 右轴显示 0-100% 固定（致命项4：可读性优先；值域 0-1）
            splitLine: { show: false }, // 网格线只留左轴——双轴双网格交叠不可读
            axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => Math.round(v * 100) + '%' }
          }
        ],
        series: [
          {
            name: '错误数量', type: 'line', data: errs, yAxisIndex: 0,
            color: ZB.PALETTE.err, symbol: 'circle', symbolSize: 5,
            lineStyle: { width: 2 },
            // 同色渐变面积（手绘图契约：红线带面积填充）
            areaStyle: {
              color: {
                type: 'linear', x: 0, y: 0, x2: 0, y2: 1,
                colorStops: [
                  { offset: 0, color: ZB.rgba('err', .30) },
                  { offset: 1, color: ZB.rgba('err', 0) }
                ]
              }
            },
            markLine
          },
          {
            name: '自愈数', type: 'line', data: heals, yAxisIndex: 0,
            color: ZB.PALETTE.heal, symbol: 'circle', symbolSize: 5, // 与自愈比例同蓝（同数据族同色系，靠双轴区分）
            lineStyle: { width: 2 }
          },
          {
            name: '占请求比例', type: 'line', data: rates, yAxisIndex: 1,
            color: ZB.PALETTE.rate, symbol: 'circle', symbolSize: 5,
            lineStyle: { width: 2 }
          },
          {
            name: '自愈比例', type: 'line', data: healRates, yAxisIndex: 1,
            color: ZB.PALETTE.heal, symbol: 'none', lineStyle: { width: 2 }
          }
        ]
      });
    }

    // 空态/失败：innerHTML 覆盖 canvas 前先 dispose（否则容器残留实例，
    // 之后重新 init 会报 "already initialized"）
    function trendFail(msgHTML) {
      if (trendChart) { trendChart.dispose(); trendChart = null; ZB._rcharts.trend = null; }
      trendBodyEl.innerHTML = '<div class="empty" style="padding:34px 20px"><p>' + msgHTML + '</p></div>';
    }
    function loadTrend() {
      const seq = ++trendSeq; // 竞态守卫：切档乱序时旧响应整包丢弃（禁 rAF/setInterval，致命项）
      ZB.api.get('/api/errors/trend?days=' + trendDays).then(r => {
        if (seq !== trendSeq) return; // 已有更新请求发出，本响应作废
        if (!r.ok || !r.data || !Array.isArray(r.data.days)) {
          trendFail('异常趋势暂不可用' +
            (r.data && r.data.error ? '：' + ZB.esc(r.data.error) : ''));
          return;
        }
        if (!r.data.days.length) { trendFail('窗口内无错误与请求数据'); return; }
        trendLast = r.data; // 供切主题重渲就地 setOption（不重拉）
        if (trendChart) {
          trendChart.setOption(trendOption(r.data), true); // notMerge：换窗全量替换
          return;
        }
        // init 前置条件（IAB 致命项）：容器可见且有尺寸（本卡在页面上部，
        // 首屏天然满足）+ 动画探测已决——animOK=false 时 chartOpts 已
        // animation:false，setOption 一次到位（首帧即终值）。
        ZB.animOK.then(() => {
          if (seq !== trendSeq) return; // 探测窗口（≤80ms）内再切档：陈旧数据不 init
          if (trendChart) { trendChart.setOption(trendOption(r.data), true); return; }
          trendBodyEl.innerHTML = ''; // 清 skeleton 占位后再 init
          trendChart = echarts.init(trendBodyEl);
          ZB._rcharts.trend = trendChart; // 成功 init 后才存（分组 tab resize 引用）
          trendChart.setOption(trendOption(r.data));
        });
      }).catch(e => { if (seq === trendSeq) trendFail('请求失败: ' + ZB.esc(String(e))); });
    }
    trendBtnsEl.addEventListener('click', ev => {
      const btn = ev.target.closest('button[data-days]');
      if (!btn) return;
      const v = Number(btn.getAttribute('data-days')) || 0;
      if (v === trendDays) return;
      trendDays = v;
      trendBtnsEl.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
      loadTrend(); // 切档重拉（窗口内全日历由后端填充）
    });
    // v15 条5：「数量/占比」视图 tab 已退役（单图双 yAxis 同屏同显，
    // review.html DOM 已删）——原 trendViewsEl 就地切轴绑定一并移除。
    window.addEventListener('resize', () => { if (trendChart) trendChart.resize(); });
    // T1b 切主题重渲注册：trendLast 闭包数据就地 setOption（未 init/空态
    // 守卫在条件内）。
    ZB._paletteRerenders.push(() => {
      if (trendChart && trendLast) trendChart.setOption(trendOption(trendLast), true);
    });
    trendBodyEl.innerHTML = '<div class="skeleton" style="height:220px"></div>';
    // 事件清单拉取（2026-10-18 数据化，源=端点）：先于 loadTrend 发起——
    // 事件通常先到即可参与首次渲染；晚到时用已有实例就地重渲一次（trendLast
    // 持最近成功数据，与切主题重渲同通道），未 init/空态守卫在条件内。
    ZB.api.get('/api/trend/events').then(r => {
      if (r.ok && r.data && Array.isArray(r.data.events)) {
        ZB.TREND_EVENTS = r.data.events;
        if (trendChart && trendLast) trendChart.setOption(trendOption(trendLast), true);
      }
    }).catch(() => { /* 端点恒 200，失败面仅本地异常：维持空清单静默 */ });
    loadTrend();
  } else if (trendCardEl) {
    const el = trendCardEl.querySelector('#trendchart');
    if (el) el.innerHTML = '<div class="empty" style="padding:34px 20px"><p>ECharts 加载失败，异常趋势不可用</p></div>';
  }

  // —— 性能面板卡（v4.5 引入，v5 双视图拆分+落位本「统计」页）：三档范围
  //    tab（7/30/0=全部）与「耗时/缓存命中率」双视图 tab（毫秒与百分比是
  //    不同数字体系，禁同轴——v5 用户反馈）；TTFT 自 tooltip 升为独立
  //    系列。切视图就地 setOption 不重拉。卡在 #stats-content 外静态存在
  //    （同上方异常趋势卡先例，档位与异常趋势卡互独立）。 ——
  const perfCardEl = document.getElementById('perf-card');
  const perfBtnsEl = document.getElementById('perfbtns');
  const perfViewsEl = document.getElementById('perfviews');
  const perfBodyEl = document.getElementById('perfchart');
  const perfSubEl = document.getElementById('perf-sub'); // v15 条3③：耗时标注行（按视图显隐）
  let perfDays = 7;      // 7 | 30 | 0（0=全部；独立于异常趋势卡 trendDays）
  let perfView = 'ms';   // 'ms' 耗时 | 'cache' 缓存命中率（双视图 tab 状态）
  let perfChart = null;  // 惰性 init：首份数据 + await animOK 后 init 一次；此后切档/切视图只 setOption
  let perfSeq = 0;       // 竞态守卫（v4.5）：请求版本号——响应回来时不匹配即整包丢弃
  let perfLast = null;   // 最近一次成功数据（视图 tab 就地重渲染用，不重拉）

  if (perfCardEl && perfBodyEl && perfBtnsEl && perfViewsEl && window.echarts) {
    // 数据 → option（纯函数，view 决定单轴体系）。术语中文化（v5）：legend
    // 纯中文；tooltip 主名中文+括号保留 P50/P90/TTFT 缩写（中英对照）。
    // 零样本日 null 断线（connectNulls:false——契约空态，数值 0 会冒充
    // 真实观测）。tooltip 回查 rows 原始行（samples 不在 series 数据里），
    // 遵守「tip 即安全 HTML」契约：日期 esc，数值纯数字。
    function perfOption(data, view) {
      const rows = data.days || [];
      const dates = rows.map(r => r.date);
      // Number(null)===0 陷阱：null/undefined 显式留 null 断线
      const nn = v => v == null ? null : Number(v);
      const p50s = rows.map(r => nn(r.p50));
      const p90s = rows.map(r => nn(r.p90));
      const ttfts = rows.map(r => nn(r.ttft_p50)); // TTFT 自 tooltip 升为系列（v5）
      const rates = rows.map(r => nn(r.cache_rate));
      // v15 条3①：cache 视图 y 轴自适应区间——数据 min-2pct/max+2pct 夹逼
      // [0,1]（原 0-1 固定时高水位直线无起伏可读性差）；全等给 ±0.02 兜底
      // 仍有微起伏；空/全 null（hasObs 只要求任一字段有值，cache 视图可全
      // null）回退 0-1——min<max 不变式恒成立（lo≤hi、pad>0、两侧夹逼）。
      const validRates = rates.filter(v => v != null);
      let cacheAxis = { min: 0, max: 1 };
      if (validRates.length) {
        const lo = Math.min.apply(null, validRates), hi = Math.max.apply(null, validRates);
        const pad = (hi - lo) * 0.02 || 0.02;
        cacheAxis = { min: Math.max(0, lo - pad), max: Math.min(1, hi + pad) };
      }
      const base = ZB.chartOpts();
      const isMs = view !== 'cache';
      return Object.assign(base, {
        // v15 条4：boundaryGap:false 下首尾 x label 半宽溢出绘图区
        // （containLabel 只把 label 整体计入 grid，类目轴端点居中 label 的
        // 左/右半宽仍在 grid 外）——left/right 额外补白让首尾 MM-DD 内缩
        // （trend 图同款）。
        grid: { left: 34, right: 38, top: 36, bottom: 6, containLabel: true },
        legend: {
          top: 0, right: 0, type: 'scroll',
          icon: 'roundRect', itemWidth: 14, itemHeight: 4,
          textStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(12) },
          data: isMs ? ['中位耗时', '90分位耗时', '首字耗时'] : ['缓存命中率']
        },
        tooltip: Object.assign(base.tooltip, {
          trigger: 'axis',
          axisPointer: { type: 'line', lineStyle: { color: ZB.rgba('slate', .4) } },
          // tooltip 不分视图，全字段列出（信息不因切视图丢失）
          formatter: params => {
            if (!params || !params.length) return '';
            const r = rows[params[0].dataIndex] || {};
            const ms = v => v == null ? '—' : ZB.fmt.num(v) + ' ms'; // mono 千分位
            return '<div class="tip-date">' + ZB.esc(r.date) + '</div>' +
              '<div class="kv"><i class="dot d-in"></i><span class="k">中位耗时（P50）</span><b class="v v-total">' + ms(r.p50) + '</b></div>' +
              '<div class="kv"><i class="dot d-p90"></i><span class="k">90分位耗时（P90）</span><b class="v v-total">' + ms(r.p90) + '</b></div>' +
              '<div class="kv"><i class="dot d-cache"></i><span class="k">首字耗时（TTFT）</span><b class="v v-total">' + ms(r.ttft_p50) + '</b></div>' +
              '<div class="kv"><i class="dot d-out"></i><span class="k">缓存命中率</span><b class="v v-in">' +
              (r.cache_rate == null ? '—' : ZB.fmt.pct(r.cache_rate)) + '</b></div>' +
              '<div class="kv"><i class="dot d-total"></i><span class="k">样本数</span><b class="v v-total">' + ZB.fmt.num(r.samples) + '</b></div>';
          }
        }),
        xAxis: {
          type: 'category',
          data: dates,
          boundaryGap: false,
          axisTick: { show: false },
          axisLine: { lineStyle: { color: ZB.rgba('edge', .25) } },
          axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => String(v).slice(5) } // MM-DD
        },
        yAxis: isMs ? {
          type: 'value',
          name: '耗时(毫秒)',
          nameTextStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), align: 'right' },
          splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
          axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => ZB.fmt.num(v) }
        } : {
          type: 'value',
          name: '命中率(%)',
          nameTextStyle: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), align: 'right' },
          min: cacheAxis.min, max: cacheAxis.max, // v15 条3①：数据区间 ±2pct 自适应（夹逼 [0,1]）
          splitLine: { lineStyle: { color: ZB.rgba('slate', .10), type: 'dashed' } },
          axisLabel: { color: ZB.PALETTE.chartInk, fontSize: ZB.fsz(11), hideOverlap: true, formatter: v => Math.round(v * 100) + '%' }
        },
        series: isMs ? [
          {
            name: '中位耗时', type: 'line', data: p50s,
            color: ZB.PALETTE.chart[0], symbol: 'circle', symbolSize: 5,
            lineStyle: { width: 2 },
            connectNulls: false // 零样本日断线（null=空态契约）
          },
          {
            name: '90分位耗时', type: 'line', data: p90s,
            color: ZB.PALETTE.p90, symbol: 'circle', symbolSize: 5, // P90 同青色系深档
            lineStyle: { width: 2 },
            connectNulls: false
          },
          {
            name: '首字耗时', type: 'line', data: ttfts,
            color: ZB.PALETTE.chart[2], symbol: 'circle', symbolSize: 5, // 紫系与青系区分（TTFT 量级独立）
            lineStyle: { width: 2 },
            connectNulls: false
          }
        ] : [
          {
            name: '缓存命中率', type: 'line', data: rates,
            color: ZB.PALETTE.chart[3], symbol: 'none', lineStyle: { width: 2 },
            connectNulls: false,
            // 命中率 30% 以下淡红警示区（借鉴 Helicone 缓存命中率健康分层：
            // >30% 视为健康区）；markArea 挂本系列——图例隐藏该线时警示区随之
            // 隐藏，silent 不挡悬停。v15 条3②：30% 健康线 markLine 已删
            // （用户裁定无信息量；y 轴自适应后 30% 刻度参照系也不再恒在场）。
            markArea: {
              silent: true,
              itemStyle: { color: ZB.rgba('err', .10) },
              data: [[{ yAxis: 0 }, { yAxis: 0.3 }]]
            }
          }
        ]
      });
    }

    // 空态/失败：innerHTML 覆盖 canvas 前先 dispose（否则容器残留实例，
    // 之后重新 init 报 "already initialized"）
    function perfFail(msgHTML) {
      if (perfChart) { perfChart.dispose(); perfChart = null; ZB._rcharts.perf = null; }
      perfBodyEl.innerHTML = '<div class="empty" style="padding:34px 20px"><p>' + msgHTML + '</p></div>';
    }
    function loadPerf() {
      const seq = ++perfSeq; // 竞态守卫：快速切档时旧响应整包丢弃（纯 fetch 序号比对）
      ZB.api.get('/api/perf/trend?days=' + perfDays).then(r => {
        if (seq !== perfSeq) return;
        if (!r.ok || !r.data || !Array.isArray(r.data.days)) {
          perfFail('性能面板暂不可用' +
            (r.data && r.data.error ? '：' + ZB.esc(r.data.error) : ''));
          return;
        }
        // 空态（全 null）：零样本日分位/命中率全 null——窗口内无一有效观测
        // 时显示卡内空态文案，不渲染全断线空图。TTFT 升为系列后同样计入
        // 有效观测判定（v5）。
        const hasObs = r.data.days.some(d =>
          d.p50 != null || d.p90 != null || d.ttft_p50 != null || d.cache_rate != null);
        if (!r.data.days.length || !hasObs) {
          perfFail('窗口内无性能样本<br>completed 请求的耗时/首字耗时/缓存命中率将在此展示');
          return;
        }
        perfLast = r.data; // 供视图 tab 就地重渲染（不重拉）
        if (perfChart) {
          perfChart.setOption(perfOption(r.data, perfView), true); // notMerge：换窗/换视图全量替换
          return;
        }
        ZB.animOK.then(() => {
          if (seq !== perfSeq) return; // 探测窗口（≤80ms）内再切档：陈旧数据不 init
          if (perfChart) { perfChart.setOption(perfOption(r.data, perfView), true); return; }
          perfBodyEl.innerHTML = ''; // 清 skeleton/空态占位后再 init
          perfChart = echarts.init(perfBodyEl);
          ZB._rcharts.perf = perfChart; // 成功 init 后才存（分组 tab resize 引用）
          perfChart.setOption(perfOption(r.data, perfView));
        });
      }).catch(e => { if (seq === perfSeq) perfFail('请求失败: ' + ZB.esc(String(e))); });
    }
    perfBtnsEl.addEventListener('click', ev => {
      const btn = ev.target.closest('button[data-days]');
      if (!btn) return;
      const v = Number(btn.getAttribute('data-days')) || 0;
      if (v === perfDays) return;
      perfDays = v;
      perfBtnsEl.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
      loadPerf(); // 切档重拉（与异常趋势卡档位互独立）
    });
    // 视图 tab：同源数据就地切轴系（不重拉 API）；图表未 init 时只记录状态。
    perfViewsEl.addEventListener('click', ev => {
      const btn = ev.target.closest('button[data-view]');
      if (!btn) return;
      const v = btn.getAttribute('data-view');
      if (v === perfView) return;
      perfView = v;
      perfViewsEl.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
      // v15 条3③：耗时标注行跟随视图——仅耗时视图显示（标注内容是 P50/
      // P90/TTFT 释义，与命中率视图无关）。
      if (perfSubEl) perfSubEl.style.display = v === 'ms' ? '' : 'none';
      if (perfChart && perfLast) perfChart.setOption(perfOption(perfLast, perfView), true);
    });
    window.addEventListener('resize', () => { if (perfChart) perfChart.resize(); });
    // T1b 切主题重渲注册：perfLast 闭包数据就地 setOption（同视图 tab 路径）。
    ZB._paletteRerenders.push(() => {
      if (perfChart && perfLast) perfChart.setOption(perfOption(perfLast, perfView), true);
    });
    perfBodyEl.innerHTML = '<div class="skeleton" style="height:220px"></div>';
    loadPerf();
  } else if (perfCardEl) {
    const el = perfCardEl.querySelector('#perfchart');
    if (el) el.innerHTML = '<div class="empty" style="padding:34px 20px"><p>ECharts 加载失败，性能面板不可用</p></div>';
  }

  // —— 报告列表（点击展开 iframe；mock 用 srcdoc，真数据直连 API URL）——
  // 任务过滤：客户端过滤（一次拉全量缓存，tab 切换不重发请求）；rep.task
  // 缺省归 integrate（旧格式文件，与 Go 端归一规则一致）。
  let reportItems = null; // null=未加载；[]=已加载空
  let reportFilter = '';
  function taskPill(task) {
    const t = task || 'integrate';
    const meta = OPS_TASKS[t] || { label: t };
    return '<span class="pill ' + (t === 'tune' ? 'orange' : 'cyan') + '">' + ZB.esc(meta.label) + '</span>';
  }

  // —— tune 结构化建议闭环（D2b）：数据源 GET /api/ops/tune-suggest
  //    （pending/tune-suggest-<date>.json 全量列表），按钮 POST 改 item
  //    status（proposed→accepted/ignored，单向流转由后端枚举校验兜底）。
  //    旧版 tune 报告无对应 json → 占位说明（建议项仍在报告 HTML 内）。 ——
  let tuneSuggests = null; // null=未加载；object: date → suggest
  let tuneSuggestError = ''; // 非空=列表请求失败（与「无建议」占位区分，修复轮）
  let suggestNotice = null; // 单条操作后的行内提示 {date,id,text,cls}（重渲染自动清除）
  let implRunning = false; // D2c：impl 实现任务在跑（锁状态，GET impl_running）
  let sugPollTimer = null; // D2c：采纳触发后的终态轮询（20s×15）
  const SUG_STATUS = {
    proposed: { label: '待处理', cls: 'orange' },
    accepted: { label: '已采纳', cls: 'green' },
    ignored: { label: '已忽略', cls: 'gray' },
    implemented: { label: '已实现', cls: 'green' },
    skipped: { label: '已跳过', cls: 'gray' }
  };
  const SUG_LEVEL_CLS = { '高': 'red', '中': 'orange', '低': 'cyan' };
  function suggestItemHTML(date, it) {
    const st = SUG_STATUS[it.status] || { label: it.status || '', cls: 'gray' };
    const buttons = it.status === 'proposed'
      ? '<button class="btn promote sm" type="button" data-sact="accepted" data-sdate="' + ZB.esc(date) + '" data-sid="' + ZB.esc(it.id) + '">采纳</button>' +
        '<button class="btn ghost sm" type="button" data-sact="ignored" data-sdate="' + ZB.esc(date) + '" data-sid="' + ZB.esc(it.id) + '">忽略</button>'
      : '';
    // D2c：实现任务在跑且本条已采纳未终态 → 处理中（琥珀）叠加徽标。
    const processing = implRunning && it.status === 'accepted'
      ? '<span class="pill orange">处理中</span>' : '';
    // 终态理由行（skipped 为何跳过 / implemented 改动摘要）。
    const reasonLine = (it.status === 'implemented' || it.status === 'skipped') && it.reason
      ? '<div class="sid" style="white-space:normal">' + (it.status === 'skipped' ? '跳过理由' : '改动摘要') + '：' + ZB.esc(it.reason) + '</div>' : '';
    const notice = suggestNotice && suggestNotice.date === date && suggestNotice.id === it.id
      ? '<div class="suggest-note pill ' + suggestNotice.cls + '" style="white-space:normal">' + ZB.esc(suggestNotice.text) + '</div>'
      : '';
    // stale 类建议（hits 数组下发：stale-lesson/stale-env 命中明细）：证据折叠
    // （<details>，summary 只留计数句——原 evidence 的「；明细：…」长尾与 hits
    // 逐行渲染冗余）+ hits 逐行列出（.sug-hit ellipsis 截断，完整文本走 title
    // 悬浮；一行=分片#entryID《标题》[死因关键词]，对齐 StaleLessonHit 契约）。
    // 其余 category 无 hits 字段，维持纯文本证据行不变。
    const evText = String(it.evidence || '—');
    const evLine = Array.isArray(it.hits) && it.hits.length
      ? '<details class="sug-evidence"><summary>证据：' + ZB.esc(evText.split('；明细：')[0]) +
        '（命中明细 ' + it.hits.length + ' 条，展开逐条看）</summary>' +
        '<div class="sug-hits">' + it.hits.map(h => {
          const row = ZB.esc(h.shard || '—') + '#' + ZB.esc(h.entryID || '—') +
            '《' + ZB.esc(h.title || '') + '》 [' + ZB.esc(h.keyword || '') + ']';
          return '<div class="sug-hit" title="' + row + '">' + row + '</div>';
        }).join('') + '</div></details>'
      : '<div class="sid" style="white-space:normal">证据：' + ZB.esc(evText) + '</div>';
    return '<div class="suggest-item">' +
      '<div class="pillrow"><span class="pill ' + (SUG_LEVEL_CLS[it.level] || 'gray') + '">' + ZB.esc(it.level || '—') + '</span>' +
      '<span class="pill ' + st.cls + '">' + ZB.esc(st.label) + '</span>' + processing + '</div>' +
      '<div style="margin-top:6px"><b>' + ZB.esc(it.title || it.id) + '</b> <span class="sid">' + ZB.esc(it.id) + (it.category ? ' · ' + ZB.esc(it.category) : '') + '</span></div>' +
      evLine +
      '<div class="sid" style="white-space:normal">建议：' + ZB.esc(it.suggestion || '—') + '</div>' +
      reasonLine +
      (buttons ? '<div class="cand-actions" style="margin-top:6px">' + buttons + '</div>' : '') +
      notice + '</div>';
  }
  function renderSuggestBoxInto(box) {
    const date = box.getAttribute('data-sdate');
    if (tuneSuggestError) {
      // 请求失败与「该报告无结构化建议」（旧版报告）是两种状态，禁共用
      // 占位文案——失败要暴露错误信息供排查。
      box.innerHTML = '<div class="muted" style="margin-top:8px">建议加载失败：' + ZB.esc(tuneSuggestError) + '</div>';
      return;
    }
    if (!tuneSuggests) {
      box.innerHTML = '<div class="skeleton" style="height:64px"></div>';
      return;
    }
    const sug = tuneSuggests[date];
    if (!sug) {
      box.innerHTML = '<div class="muted" style="margin-top:8px">该报告无结构化建议（旧版报告，建议项在报告 HTML 内）</div>';
      return;
    }
    const items = sug.items || [];
    box.innerHTML = '<div class="sid" style="margin:10px 0 2px">结构化建议（' + items.length + ' 条；采纳后由后续会话读取 pending/tune-suggest-' + ZB.esc(date) + '.json 实现）</div>' +
      (items.length ? items.map(it => suggestItemHTML(date, it)).join('') : '<div class="muted">本次调优无建议项</div>');
  }
  function refreshSuggestBoxes(date) {
    // date 直拼属性选择器：值受后端 ^\d{4}-\d{2}-\d{2}$ 正则约束（HTML 转义
    // 反而会破坏选择器语义），无注入面。
    reportListEl.querySelectorAll('.suggest-box' + (date ? '[data-sdate="' + date + '"]' : '')).forEach(renderSuggestBoxInto);
  }
  // D2c：采纳触发后的终态轮询——20s 间隔×15 次（5 分钟）；impl_running
  // 转 false（锁释放=进程退出=终态已回写）或达上限即停。重复采纳只保持
  // 一个计时器。页面导航=整页加载，计时器随页面销毁，无泄漏面。
  function stopSuggestPolling() {
    if (sugPollTimer) { clearInterval(sugPollTimer); sugPollTimer = null; }
  }
  function startSuggestPolling() {
    if (sugPollTimer) return;
    let tries = 0;
    sugPollTimer = setInterval(() => {
      tries++;
      loadTuneSuggests().then(() => {
        if (!implRunning || tries >= 15) stopSuggestPolling();
      });
      if (tries >= 15) stopSuggestPolling();
    }, 20000);
  }
  function loadTuneSuggests() {
    return ZB.api.get('/api/ops/tune-suggest').then(r => {
      if (!r.ok || !r.data || !Array.isArray(r.data.suggests)) {
        tuneSuggestError = r.ok ? '响应格式异常（suggests 非数组）'
          : '（' + r.code + '）' + (r.data && r.data.error ? r.data.error : '请求失败');
        tuneSuggests = {};
      } else {
        tuneSuggestError = '';
        implRunning = !!r.data.impl_running;
        const map = {};
        for (const s of r.data.suggests) map[s.date] = s;
        tuneSuggests = map;
      }
      refreshSuggestBoxes();
    }).catch(e => {
      tuneSuggestError = String(e);
      tuneSuggests = {};
      refreshSuggestBoxes();
    });
  }
  // 报告列表分页（v14 按日合并）：行单元=日期，每天一条 details（summary=
  // 当日任务 pill 组+日期+合计大小，展开后每任务一节）；报告无上限增长仍
  // 需分页，per 作用于日期数组。翻页保留展开态——openKey 存纯 date，重渲
  // 命中时恢复 open 并对当前过滤下实际渲染的每个 iframe 显式触发加载
  // （kb 先例同款；不赌程序赋值 open 必达 toggle 事件的 webview 兼容性；
  // 过滤掉的段无对应节点，querySelectorAll 遍历天然跳过、禁按 task 硬取）。
  // tuneSuggests 已缓存不重拉，翻页重建 DOM 后 refreshSuggestBoxes 按
  // data-sdate 重定位安全。
  let reportPage = 1;
  let reportOpenKey = '';
  // v15 行内 tab 互斥：双任务日展开后一个显示一个隐藏。全局只记「最后选择的
  // 任务」（行间 DOM 独立切换），翻页恢复展开态时按它定激活段——与
  // reportOpenKey 同层的恢复语义，缺省 integrate（=段名序首位，翻页无感）。
  let reportOpenTask = 'integrate';
  // 单任务段：段头（pill+标题+单项大小+runs pills）+ iframe 正文（data-src
  // 存真实 URL，懒加载时取用）+（仅 tune）结构化建议盒。data-task 供行内
  // tab 互斥切换定位；hidden 由调用方按激活 tab 决定（v15 双段不再竖排）。
  function reportSectionHTML(rep, hidden) {
    const task = rep.task || 'integrate'; // 缺省归 integrate（与 Go 端归一一致）
    const runs = (rep.runs || []).map(run =>
      '<span class="pill cyan" style="white-space:nowrap">' + ZB.esc(run.session) + (run.model ? ' · ' + ZB.esc(run.model) : '') +
      ' · ' + ZB.fmt.tokensHTML(run.tokens) + ' · ' + ZB.esc(run.time) + '</span>').join(' ');
    // D2a：URL 带 task（本体端点按前缀探测 tune-<date>.html；
    // 缺省 integrate 兼容旧平铺文件——integrate 报告显式传值同归一）。
    return '<section class="rsec"' + (hidden ? ' hidden' : '') + ' data-task="' + task + '"><header>' + taskPill(rep.task) +
      '<span>' + ZB.esc(rep.title) + '</span>' +
      '<span class="sid" style="white-space:nowrap">' + ZB.fmt.bytesHTML(rep.size) + '</span>' +
      runs + '</header>' +
      '<iframe class="report-frame" sandbox="allow-same-origin" loading="lazy" data-src="/api/ops/reports/' + ZB.esc(rep.date) + '?task=' + encodeURIComponent(task) + '"></iframe>' +
      (task === 'tune' ? '<div class="suggest-box" data-sdate="' + ZB.esc(rep.date) + '"></div>' : '') +
      '</section>';
  }
  // v15 条1：报告 iframe 高度自适应（禁内滚动条）。sandbox=
  // allow-same-origin（仍无 allow-scripts——报告是 zb 自产静态 HTML，
  // 执行面不放开）允许父页同源读 contentDocument.scrollHeight 写内联
  // 高度；读不到（异常/UA 拦截）不动，保留 theme.css 26.25rem 兜底
  // （fail-open=加载中/降级态仍可见）。内容后续变化（报告内 details 段
  // 展开/收起等原生交互）由 MutationObserver 回调同步，行内 tab 切换后
  // syncReportRowTask 直调重量的——**禁 rAF/onresize 依赖链**（IAB 节流
  // 坑，v3 用量页图表全空事故同源）。
  function sizeReportFrame(frame) {
    try {
      const doc = frame.contentDocument;
      if (!doc) return;
      const h = Math.max(
        doc.documentElement ? doc.documentElement.scrollHeight : 0,
        doc.body ? doc.body.scrollHeight : 0);
      // +2 补偿 border-box 上下边框（1px×2），否则内容恒高出视口 2px 内滚动条复现
      if (h > 0) frame.style.height = (h + 2) + 'px';
    } catch (e) { /* 跨源/未就绪：保留缺省高度 */ }
  }
  function watchReportFrame(frame) {
    sizeReportFrame(frame);
    try {
      const doc = frame.contentDocument;
      if (!doc || frame.dataset.watched === '1') return;
      frame.dataset.watched = '1';
      const root = doc.documentElement || doc.body;
      if (!root) return;
      new MutationObserver(() => sizeReportFrame(frame)).observe(root, {
        childList: true, subtree: true,
        attributes: true, attributeFilter: ['open', 'style', 'class']
      });
    } catch (e) { /* fail-open：不观察，保留 load 时量的初始高度 */ }
  }
  // iframe 懒加载（独立函数：展开恢复与行内 tab 切换两处调用）：每节独立
  // dataset.loaded 防重；hidden 段跳过——切 tab 显示时才载（「一个显示一个
  // 隐藏」心智+首开流量减半）；mock 模式 iframe 不走 fetch 拦截，取 html 后
  // srcdoc 内嵌。load 一次挂高度观察（srcdoc 分支同样触发 load 事件）。
  function loadReportFrames(scope) {
    scope.querySelectorAll('iframe.report-frame[data-src]').forEach(frame => {
      if (frame.dataset.loaded === '1') return;
      if (frame.closest('section[hidden]')) return;
      frame.dataset.loaded = '1';
      frame.addEventListener('load', () => watchReportFrame(frame));
      const url = frame.getAttribute('data-src');
      if (MOCK) {
        ZB.api.get(url).then(rr => { frame.srcdoc = rr.ok ? (rr.data.html || '') : '<p>报告加载失败</p>'; });
      } else {
        frame.src = url;
      }
    });
  }
  // 行内激活段同步（v16 三处复用：行内 tab 点击/summary pill 点击/展开恢复）：
  // tab 高亮+段落互斥 hidden+懒加载新显示段。multi 语义红线：行内有 .rtabs
  // 才双段互斥——单任务日/过滤模式唯一段永不隐藏（其 data-task 可能≠当前
  // reportOpenTask，盲比对会把唯一段藏黑）。
  function syncReportRowTask(det, task) {
    const multi = !!det.querySelector('.rtabs');
    det.querySelectorAll('.rtabs button').forEach(b =>
      b.classList.toggle('active', b.getAttribute('data-rtab') === task));
    det.querySelectorAll('section.rsec').forEach(sec => {
      sec.hidden = multi && sec.getAttribute('data-task') !== task;
    });
    if (det.open) {
      loadReportFrames(det);
      // v15 条1：切 tab 新显示的段此前可能曾在 display:none 下完成加载，
      // 其时 scrollHeight 不可靠——显示后直调重量的（同步调用非 rAF）。
      det.querySelectorAll('iframe.report-frame[data-loaded="1"]').forEach(f => {
        if (!f.closest('section[hidden]')) sizeReportFrame(f);
      });
    }
  }
  function renderReports() {
    // Map 按 date 分组、保持首现顺序（=后端 date 降序）——禁「相邻同日才
    // 合并」式扫描：条目顺序或间距变化不损分组正确性。reportFilter 非空
    // 仅保留含该任务的日期，行内只渲该任务节。
    const byDate = new Map();
    for (const rep of reportItems) {
      const task = rep.task || 'integrate';
      if (reportFilter && task !== reportFilter) continue;
      if (!byDate.has(rep.date)) byDate.set(rep.date, []);
      byDate.get(rep.date).push(rep);
    }
    const days = Array.from(byDate.keys());
    if (!days.length) {
      reportListEl.innerHTML = '<div class="empty">' + emptySVG('doc') + '<p>' +
        (reportFilter ? '该任务暂无报告' : '尚无整理报告') + '</p></div>';
      return;
    }
    const per = ZB.getPageSize(); // 全局每页条数（pager 内可选 10/20）
    const totalPages = Math.max(1, Math.ceil(days.length / per));
    if (reportPage > totalPages) reportPage = totalPages;
    reportListEl.textContent = '';
    days.slice((reportPage - 1) * per, reportPage * per).forEach(date => {
      // 段序=task 名序（integrate 前 tune 后），显式排序不依赖后端同日排序。
      const reps = byDate.get(date).slice().sort((a, b) =>
        (a.task || 'integrate').localeCompare(b.task || 'integrate'));
      const det = document.createElement('details');
      det.className = 'report-item';
      det.setAttribute('data-rdate', date); // 值受后端 ^\d{4}-\d{2}-\d{2}$ 约束，无注入面
      const totalSize = reps.reduce((sum, r) => sum + (r.size || 0), 0);
      // v15 行内任务 tab：仅双任务日渲染（复用 .seg 组件+文案与过滤 tab 一致），
      // 激活段外全部 hidden——点整理只看整理、点调优只看调优；单任务日/过滤
      // 模式单段直出无 tab（现状形态）。
      const multi = reps.length > 1;
      const tabsHTML = multi ? '<div class="seg rtabs">' + reps.map(r => {
        const task = r.task || 'integrate';
        return '<button type="button" data-rtab="' + task + '"' +
          (task === reportOpenTask ? ' class="active"' : '') + '>' +
          ZB.esc((OPS_TASKS[task] || { label: task }).label) + '</button>';
      }).join('') + '</div>' : '';
      // v16 summary 任务 pill=点击目标（.pill.click 现成样式）：点哪个 pill
      // 展开哪个段；data-rjump 供委托定位（段头 pill 无切换语义不带）。
      det.innerHTML = '<summary><span>' + reps.map(r => {
        const t = r.task || 'integrate';
        return '<span class="pill ' + (t === 'tune' ? 'orange' : 'cyan') + ' click" data-rjump="' + t + '">' +
          ZB.esc((OPS_TASKS[t] || { label: t }).label) + '</span>';
      }).join(' ') + ' ' + ZB.esc(date) + '</span>' +
        '<span class="rmeta">合计 ' + ZB.fmt.bytesHTML(totalSize) + '</span></summary>' +
        '<div class="rbody">' + tabsHTML +
        reps.map(r => reportSectionHTML(r, multi && (r.task || 'integrate') !== reportOpenTask)).join('') + '</div>';
      det.addEventListener('toggle', () => {
        // 展开/收起同步 openKey（翻页回来恢复展开态；v14 起纯 date）
        reportOpenKey = det.open ? date : (reportOpenKey === date ? '' : reportOpenKey);
        // v16 展开按全局最后选择同步激活段：行渲染在先、reportOpenTask 可能
        // 在他行已被改过，旧逻辑展开他行仍显渲染时刻旧段（sync 幂等+内含懒加载）
        if (det.open) syncReportRowTask(det, reportOpenTask);
      });
      det.querySelectorAll('.suggest-box').forEach(renderSuggestBoxInto);
      if (reportOpenKey === date) { // 翻页回来时恢复该日展开态（kb 先例）
        det.open = true; // toggle 异步 fire 会再 sync（幂等），同步先跑不依赖时序
        syncReportRowTask(det, reportOpenTask);
      }
      reportListEl.appendChild(det);
    });
    reportListEl.appendChild(ZB.makePager(reportPage, totalPages, p => { // 无条件挂载：单页轻量 pager 保留条数选择器入口
      reportPage = p;
      renderReports();
      const y = reportListEl.getBoundingClientRect().top + window.scrollY - 110;
      scrollToY(Math.max(0, y));
    }));
  }
  function loadReports() {
    ZB.api.get('/api/ops/reports').then(r => {
      if (!r.ok) { reportListEl.innerHTML = '<div class="muted">报告列表加载失败: ' + ZB.esc(r.data && r.data.error) + '</div>'; return; }
      reportItems = r.data || [];
      reportPage = 1; // 重新拉取：页码重置（列表可能变长）
      renderReports();
    }).catch(e => { reportListEl.innerHTML = '<div class="muted">报告列表加载失败: ' + ZB.esc(String(e)) + '</div>'; });
  }
  reportTabsEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-rtask]');
    if (!btn) return;
    reportFilter = btn.getAttribute('data-rtask');
    reportTabsEl.querySelectorAll('button').forEach(b => b.classList.toggle('active', b === btn));
    if (reportItems) { reportPage = 1; renderReports(); } // 过滤切换页码重置
  });
  // v15 行内任务 tab 切换（委托挂一次：renderReports 重建 DOM，同 data-sact
  // 纪律）：本展开行内互斥换段+懒加载新显示段；reportOpenTask 全局记最后
  // 选择（翻页恢复 tab 态），不影响他行已展开的段。
  reportListEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-rtab]');
    if (!btn) return;
    const det = btn.closest('details.report-item');
    if (!det) return;
    reportOpenTask = btn.getAttribute('data-rtab');
    syncReportRowTask(det, reportOpenTask);
  });
  // v16 summary 任务 pill 直达：点哪个 pill 展开哪个段；preventDefault 必须先行
  // ——summary 默认 toggle 会在行已展开时误收起。全局记忆同步更新，故点行
  // 其他位置（日期文字/rmeta，走默认 toggle）展开的就是「上次选择的段」。
  reportListEl.addEventListener('click', ev => {
    const jump = ev.target.closest('span[data-rjump]');
    if (!jump) return;
    const det = jump.closest('details.report-item');
    if (!det) return;
    ev.preventDefault();
    reportOpenTask = jump.getAttribute('data-rjump');
    det.open = true; // toggle 异步 fire 会再 sync（幂等），同步先跑不依赖时序
    syncReportRowTask(det, reportOpenTask);
  });
  // 采纳/忽略（事件委托：renderReports/refreshSuggestBoxes 重建 DOM，
  // 逐按钮绑定会丢——同 scopetabs 一次绑定纪律）。
  reportListEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-sact]');
    if (!btn) return;
    const date = btn.getAttribute('data-sdate');
    const id = btn.getAttribute('data-sid');
    const status = btn.getAttribute('data-sact');
    btn.disabled = true;
    ZB.api.post('/api/ops/tune-suggest', { date: date, id: id, status: status }).then(r => {
      if (r.ok) {
        if (tuneSuggests) tuneSuggests[date] = r.data; // 回显=更新后完整文件
        if (status === 'accepted') {
          // D2c：按 triggered/queued 分支提示触发结果并启动终态轮询。
          const trig = r.data.triggered || 'none';
          let text;
          if (r.data.queued || trig === 'queued') {
            text = '已采纳——已在队列，当前实现任务结束后自动处理（含本条）';
          } else if (trig === 'started') {
            text = '已采纳——已触发实现任务（headless 代理将实现全部 accepted 项并回写终态，约每 20 秒自动刷新）';
          } else if (trig === 'no-key') {
            text = '已采纳——未配 key，仅记录采纳（配置 key 后下次采纳自动实现）';
          } else {
            text = '已采纳——后续会话让代理读取 pending/tune-suggest-' + date + '.json 实现 accepted 项';
          }
          suggestNotice = { date: date, id: id, cls: 'green', text: text };
          if (trig === 'started' || trig === 'queued') {
            implRunning = true; // 即时反馈（等首轮轮询确认真实锁状态）
            startSuggestPolling();
          }
        } else {
          suggestNotice = null;
        }
      } else {
        suggestNotice = { date: date, id: id, cls: 'red',
          text: '操作失败（' + r.code + '）：' + (r.data && r.data.error ? r.data.error : '请求失败') };
      }
      refreshSuggestBoxes(date);
    }).catch(e => {
      suggestNotice = { date: date, id: id, cls: 'red', text: '请求失败: ' + String(e) };
      refreshSuggestBoxes(date);
    });
  });


  loadStats();
  loadGuardHits();
  loadReports();
  loadTuneSuggests();
};

// ------------------------- projects（进度台账·2026-12-25 REQ-019 重做） -------------------------
// 只读三新端点（/trace、/trace/reqs/{REQ}、/trace/timeline）+ 既有项目列表/
// 续接点/各项目待办；功能点 × 测试轮次主表 + 选中功能点详情（变化记录/用例
// 矩阵）+ 项目时间线。无图表不触 rAF 面（app.js 全文 rAF 仍只 animOK 两处）；
// 无 confirm/alert/prompt；汇总卡走 statCard；标题列 span.lg-ell + title。
// 契约 mock=?mock=1（mock.js 镜像三个新接口）。
// 轮次区横向滚动定位（主表/矩阵共用）：真横滚时给首列吸左打标（lg-overflow），
// 并把横向滚动停在第一个轮次列左缘（= 吸左列宽度处），避免最旧/新展开的轮次被吸左列盖住。
function lgAlignRounds(container) {
  const wrap = container.querySelector('.lg-tscroll');
  if (!wrap) return;
  const over = wrap.scrollWidth > wrap.clientWidth + 1;
  wrap.classList.toggle('lg-overflow', over);
  if (!over) { wrap.scrollLeft = 0; return; }
  const sticky = wrap.querySelector('thead th');
  const sw = sticky ? sticky.getBoundingClientRect().width : 0;
  wrap.scrollLeft = Math.round(sw);
}

// 台账页 resize 监听：模块级只绑一次（页面切换/重复进入不重复绑定）；回调里仅在台账页
// 且目标元素存在时重算主表/矩阵的横滚态与轮次对齐，防抖 150ms。
// lgResizeHook 由台账页控制器挂接（未手动翻页时按新宽度重算轮次窗口 N）。
let lgResizeHook = null;
(function () {
  const RESIZE_DEBOUNCE_MS = 150;
  let timer = 0;
  window.addEventListener('resize', function () {
    if (!document.body || document.body.getAttribute('data-page') !== 'projects') return;
    if (timer) clearTimeout(timer);
    timer = setTimeout(function () {
      timer = 0;
      if (!document.body || document.body.getAttribute('data-page') !== 'projects') return;
      if (lgResizeHook) lgResizeHook();
      const main = document.getElementById('lg-maintable');
      const matrix = document.getElementById('lg-matrix');
      if (main) lgAlignRounds(main);
      if (matrix) lgAlignRounds(matrix);
    }, RESIZE_DEBOUNCE_MS);
  });
})();

pages.projects = function () {
  const chipsEl = document.getElementById('lg-chips');
  const refreshEl = document.getElementById('lg-refresh');
  const gateEl = document.getElementById('lg-gate');
  const statsEl = document.getElementById('lg-stats');
  const errEl = document.getElementById('lg-error');
  const projEl = document.getElementById('lg-projname');
  const projSubEl = document.getElementById('lg-projsub');
  const roundBarEl = document.getElementById('lg-roundbar');
  const mainTableEl = document.getElementById('lg-maintable');
  const detailEl = document.getElementById('lg-detail');
  const detailHeadEl = document.getElementById('lg-detail-head');
  const changesEl = document.getElementById('lg-changes');
  const testsFilterEl = document.getElementById('lg-tests-filter');
  const testListEl = document.getElementById('lg-testlist');
  const matrixEl = document.getElementById('lg-matrix');
  const matrixOutEl = document.getElementById('lg-matrix-out');
  const commitListEl = document.getElementById('lg-commitlist');
  const tlFilterEl = document.getElementById('lg-tl-filter');
  const tlListEl = document.getElementById('lg-tl-list');
  const tlMoreEl = document.getElementById('lg-tl-more');
  const pendingEl = document.getElementById('lg-pending');
  const cpEl = document.getElementById('lg-cp');
  const tabsEl = document.getElementById('lg-tabs');
  const mainEl = document.getElementById('lg-main');
  const testsSecEl = document.getElementById('lg-tests');
  const timelineSecEl = document.getElementById('lg-timeline');
  const asideEl = document.getElementById('lg-aside');
  const modalEl = document.getElementById('lg-modal');
  const testsCntEl = document.getElementById('lg-tab-tests');
  const asideCntEl = document.getElementById('lg-tab-aside');
  const filterEl = document.getElementById('lg-filter');
  const qEl = document.getElementById('lg-q');
  const fchipsEl = document.getElementById('lg-fchips');
  const fcountEl = document.getElementById('lg-fcount');
  const fclearEl = document.getElementById('lg-fclear');

  // 条数与阈值具名（禁魔法数字）
  const MAIN_ROUNDS = 6;     // 主表最多显示的最近轮次数（放不下时自适应减少）
  const MIN_ROUNDS = 2;      // 主表轮次窗口下限：放不下才横滚（首列吸左）
  const MATRIX_COLS = 6;     // 矩阵默认显示的最近相关轮次数（6 列 × 5.5rem 在详情右栏内不横滚）
  const MATRIX_STEP = 8;     // 矩阵每次展开追加的轮次数
  const TL_LIMIT = 60;       // 时间线每页条数（契约上限 200）
  const SHORT_SHA = 7;       // 短提交号长度
  const COPY_FEEDBACK_MS = 1500;
  const OPEN_STATUS = ['todo', 'doing', 'fixing'];
  // 页签：URL hash 键 tab= 与 localStorage 记忆键（缺省/非法=items）
  const TAB_KEY = 'zb-lg-tab';
  const VALID_TABS = ['items', 'tests', 'timeline', 'aside'];
  // 主表列宽口径（与 theme.css 的 clamp 类同值）：用于按容器宽度算放得下的轮次数 N
  const ITEM_COL_MIN_REM = 18, ITEM_COL_VW = 32, ITEM_COL_MAX_REM = 36;
  const CHANGE_COL_MIN_REM = 12, CHANGE_COL_VW = 16, CHANGE_COL_MAX_REM = 17;
  const FIXED_COLS_REM = 5.5 + 5.5 + 7; // 状态 + 用例 + 关联提交
  const ROUND_COL_REM = 7;

  // slug→中文标签与 pill 色档（服务端给 status_label 时优先用服务端文案）
  const ST = {
    todo: ['待办', 'orange'], doing: ['进行', 'orange'], fixing: ['修复中', 'orange'],
    delivered: ['已交付', 'green'], accepted: ['已验收', 'green'],
    shelved: ['搁置', 'gray'], void: ['作废', 'gray'],
    pending: ['待验证', 'gray'], pass: ['通过', 'green'], fail: ['失败', 'red'], blocked: ['阻塞', 'orange'],
    open: ['待处理', 'orange'], processed: ['已落实', 'green'], dismissed: ['已忽略', 'gray']
  };
  // 时间线圆点按事件类型着色（仅主题现有令牌）
  const TL_COLOR = {
    item: 'cyan', commit: 'cyan', deploy: 'indigo', status: 'amber', note: 'gray',
    migrate: 'gray', checkpoint: 'violet', test: 'teal', test_update: 'teal',
    test_run: 'teal', intake: 'rose', progress: 'indigo'
  };
  // 轮次表头触发来源单字标记（键=接口 trigger 值，未知值不显示；全称仍在表头 title 里）
  const TRIG_MARK = {
    cli: '手', verify: '验', test: '测', deploy: '部',
    regress: '回', legacy: '史', synced: '同', commit: '提'
  };
  // 时间线筛选条悬停口径说明（仅 commit 项与汇总卡「关联提交」口径不同需注明）
  const TL_KIND_TIP = {
    commit: '台账里记录的提交事件条数（含合并提交与按 git 历史补记的）'
  };

  let projects = [];
  let currentId = null;
  let trace = null;        // 接口一：/trace
  let selectedReq = null;
  let detail = null;       // 接口二：/trace/reqs/{REQ}
  let detailSeq = 0;       // 过期响应丢弃计数
  let roundBack = 0;       // 主表轮次窗口相对最新轮的偏移（0=最新）
  let onlyFull = false;    // 只看全量轮次
  let matrixCols = MATRIX_COLS;
  let cellSel = null;      // { testId, roundId }
  let tlKinds = [];        // 时间线类型筛选（空=全部）
  let tlItems = [];
  let tlMore = false;
  let tlSeq = 0;
  let tlCursorTs = '';      // 时间线翻页游标：上页响应的 next_before_ts（时间倒序游标）
  let tlCursorSeq = 0;      // 时间线翻页游标：上页响应的 next_before_seq
  let tlLoading = false;
  let tlErrShown = false;   // 当前错误条是否来自时间线加载失败（后续成功时清除）
  const tlExpanded = new Set(); // 时间线条目已展开全部功能点胶囊的 seq 集合
  let testFilter = 'all';  // 用例清单筛选：all|fail|pending|manual
  // 功能清单筛选（三组单选 + 关键字；写进 URL hash：q= st= tt= ty=）
  const FS_ST = ['doing', 'delivered', 'accepted', 'shelved'];   // 状态档（all=不过滤）
  const FS_TT = ['fail', 'untested'];                            // 测试情况档
  const FS_TY = ['req', 'bug'];                                  // 类型档
  let fState = { q: '', st: 'all', tt: 'all', ty: 'all' };
  let fActive = false;     // 当前是否有生效的筛选（决定「清除筛选」按钮显示）
  let activeTab = 'items'; // 当前页签：items|tests|timeline|aside
  let roundPaged = false;  // 用户手动点过「更早/更新」：resize 不再自动重算轮次窗口
  let pendingCount = null; // 各项目待办条数（null=尚未拿到，不显示数字）
  let openerEl = null;     // 打开弹窗的触发元素（关闭后焦点回位）
  let lastFocusReq = '';   // 最近打开弹窗的功能点编号（焦点回退行定位）

  function pillOf(it) {
    const st = it.status || '';
    const hit = ST[st] || [it.status_label || st, 'gray'];
    const label = it.status_label || hit[0];
    return '<span class="pill ' + hit[1] + '">' + ZB.esc(label) + '</span>';
  }
  function pillRaw(status) {
    const hit = ST[status] || [status, 'gray'];
    return '<span class="pill ' + hit[1] + '">' + ZB.esc(hit[0]) + '</span>';
  }
  function shortRoot(root) {
    const parts = String(root || '').split(/[\\/]/).filter(Boolean);
    return parts[parts.length - 1] || root || '';
  }
  function pad2(n) { return (n < 10 ? '0' : '') + n; }
  // 服务端 UTC 时间（可能带 9 位小数）→ 本地「MM-DD HH:mm」
  function fmtLocal(ts) {
    if (!ts) return '—';
    const norm = String(ts).replace(/(\.\d{3})\d+/, '$1');
    const d = new Date(norm);
    if (isNaN(d.getTime())) return String(ts).slice(5, 16).replace('T', ' ');
    return pad2(d.getMonth() + 1) + '-' + pad2(d.getDate()) + ' ' + pad2(d.getHours()) + ':' + pad2(d.getMinutes());
  }
  function runShort(commit) {
    const s = String(commit || '').toLowerCase();
    return s ? s.slice(0, SHORT_SHA) : '—';
  }
  function enc(s) { return encodeURIComponent(s); }

  function setError(msg) {
    if (!msg) { errEl.hidden = true; errEl.textContent = ''; return; }
    errEl.hidden = false;
    errEl.textContent = msg;
  }
  function apiFail(what, r) {
    const msg = (r && r.data && r.data.error) || (r && r.code ? ('HTTP ' + r.code) : '网络错误');
    setError(what + '：' + msg);
  }

  // 深链：#proj=<项目id>&req=REQ-018&tab=items|tests|timeline|aside（加载时读取；
  // 选中/切换/换页签时 replaceState 写回；tab 缺省/非法=items，现有 proj/req 语义不变）
  function readHash() {
    const out = { proj: '', req: '', tab: '', q: '', st: 'all', tt: 'all', ty: 'all' };
    const h = String(location.hash || '').replace(/^#/, '');
    if (!h) return out;
    h.split('&').forEach(kv => {
      const i = kv.indexOf('=');
      if (i < 0) return;
      const k = kv.slice(0, i);
      let v = kv.slice(i + 1);
      try { v = decodeURIComponent(v); } catch (e) { /* 非法转义按原样 */ }
      if (k === 'proj') out.proj = v.trim().toLowerCase();
      else if (k === 'req') out.req = v.trim().toUpperCase();
      else if (k === 'q') out.q = v.trim().slice(0, 80);
      else if (k === 'st' && FS_ST.indexOf(v) >= 0) out.st = v;
      else if (k === 'tt' && FS_TT.indexOf(v) >= 0) out.tt = v;
      else if (k === 'ty' && FS_TY.indexOf(v) >= 0) out.ty = v;
      else if (k === 'tab') {
        const t = v.trim().toLowerCase();
        // hash 显式给了 tab 就优先于 localStorage；非法值按缺省 items
        out.tab = VALID_TABS.indexOf(t) >= 0 ? t : 'items';
      }
    });
    return out;
  }
  function writeHash() {
    const parts = [];
    if (currentId) parts.push('proj=' + enc(currentId));
    if (selectedReq) parts.push('req=' + enc(selectedReq));
    if (activeTab !== 'items') parts.push('tab=' + enc(activeTab));
    // 筛选条件只在非默认时写入（网址保持干净；筛选条件可分享、刷新后还原）
    if (fState.q) parts.push('q=' + enc(fState.q));
    if (fState.st !== 'all') parts.push('st=' + enc(fState.st));
    if (fState.tt !== 'all') parts.push('tt=' + enc(fState.tt));
    if (fState.ty !== 'all') parts.push('ty=' + enc(fState.ty));
    const h = parts.length ? '#' + parts.join('&') : '';
    try { history.replaceState(null, '', location.pathname + location.search + h); } catch (e) { /* file:// 等场景忽略 */ }
  }

  function storedTab() {
    try {
      const v = localStorage.getItem(TAB_KEY);
      return VALID_TABS.indexOf(v) >= 0 ? v : '';
    } catch (e) { return ''; }
  }
  // 切页签：只切换 hidden 属性与 tab 态（无动画/无 rAF）；persist=写入 localStorage 与 hash
  function setTab(name, persist) {
    if (VALID_TABS.indexOf(name) < 0) name = 'items';
    activeTab = name;
    if (tabsEl) {
      tabsEl.querySelectorAll('button[data-lgtab]').forEach(b => {
        const on = b.getAttribute('data-lgtab') === name;
        b.classList.toggle('active', on);
        b.setAttribute('aria-selected', on ? 'true' : 'false');
      });
    }
    if (mainEl) mainEl.hidden = name !== 'items';
    if (testsSecEl) testsSecEl.hidden = name !== 'tests';
    if (timelineSecEl) timelineSecEl.hidden = name !== 'timeline';
    if (asideEl) asideEl.hidden = name !== 'aside';
    // 筛选条只服务于功能清单与测试用例两个页签
    if (filterEl) filterEl.hidden = !(name === 'items' || name === 'tests');
    if (persist) {
      try { localStorage.setItem(TAB_KEY, name); } catch (e) { /* 持久化失败不影响当次 */ }
      writeHash();
    }
    // 主表从隐藏态恢复可见时容器宽度才有效，重算轮次窗口 N；
    // 用例清单共用搜索/筛选，从隐藏恢复时也要按当前条件重渲染（否则搜索后切页签仍显示旧全量列表）
    if (name === 'items' && trace && currentId) renderMain();
    if (name === 'tests' && trace && currentId) renderTestList();
  }
  function setTabCount(el, n, warn, showZero) {
    if (!el) return;
    const v = (n === null || n === undefined) ? NaN : Number(n);
    if (!Number.isFinite(v) || (!showZero && v <= 0)) {
      el.textContent = '';
      el.hidden = true;
      el.classList.remove('warn');
      return;
    }
    el.hidden = false;
    el.textContent = String(v);
    el.classList.toggle('warn', !!warn && v > 0);
  }
  function renderTabCounts() {
    const c = (trace && !trace.error && trace.counts) || {};
    const testsN = trace
      ? (Number.isFinite(Number(c.tests)) ? Number(c.tests) : ((trace.tests || []).length))
      : null;
    setTabCount(testsCntEl, testsN, false, true);
    let asideN = null;
    if (pendingCount !== null) asideN = pendingCount;
    else if (Number.isFinite(Number(c.intakes_open))) asideN = Number(c.intakes_open);
    setTabCount(asideCntEl, asideN, true, false);
  }

  // 主表轮次窗口宽度计算（与 theme.css 列宽 clamp 同口径）
  function remPx() {
    const v = parseFloat(getComputedStyle(document.documentElement).fontSize);
    return Number.isFinite(v) && v > 0 ? v : 16;
  }
  function clampRemPx(loRem, vw, hiRem) {
    const r = remPx();
    const v = window.innerWidth * vw / 100;
    return Math.max(loRem * r, Math.min(v, hiRem * r));
  }
  // 剩余宽度 = 容器宽 - 功能点列 - 最近变化列 - 状态/用例/关联提交固定列；
  // N = floor(剩余 ÷ 单轮列宽)，夹在 [MIN_ROUNDS, MAIN_ROUNDS]；放不下最少 2 轮横滚。
  function roundWindowForWidth(availPx) {
    const r = remPx();
    if (!(availPx > 0)) return MIN_ROUNDS;
    const itemW = clampRemPx(ITEM_COL_MIN_REM, ITEM_COL_VW, ITEM_COL_MAX_REM);
    const changeW = clampRemPx(CHANGE_COL_MIN_REM, CHANGE_COL_VW, CHANGE_COL_MAX_REM);
    const fixedW = FIXED_COLS_REM * r;
    const roundW = ROUND_COL_REM * r;
    const fit = Math.floor((availPx - itemW - changeW - fixedW) / roundW);
    return Math.max(MIN_ROUNDS, Math.min(MAIN_ROUNDS, fit));
  }

  function eligibleProjects() {
    // 有功能点/缺陷、有活动（最近事件时间非空）/有用例/有待处理用户点，或库损坏/未迁移（error 非空）
    // 都要保留在切换条里，避免用户看不到坏库或自动新建的空库；空库无事件仍不显示
    return projects.filter(p => (((Number(p.reqs_total) || 0) + (Number(p.bugs_total) || 0)) > 0)
      || !!p.error || !!p.last_activity
      || (Number(p.tests_total) || 0) > 0 || (Number(p.intakes_open) || 0) > 0);
  }
  function itemsList() {
    if (!trace) return [];
    const reqs = trace.reqs || [];
    const bugs = trace.bugs || [];
    // 类型标签（需求/缺陷）：筛选与计数用，不参与渲染
    reqs.forEach(x => { x._ty = 'req'; });
    bugs.forEach(x => { x._ty = 'bug'; });
    return reqs.concat(bugs);
  }

  // —— 功能清单筛选 ——
  // 功能清单主表实际显示的行：关键字 + 状态 + 测试情况 + 类型 逐层叠加
  function filteredItems() {
    const all = itemsList();
    const q = fState.q.toLowerCase();
    return all.filter(it => {
      if (q && (String(it.id || '') + ' ' + String(it.title || '')).toLowerCase().indexOf(q) < 0) return false;
      const t = it.tests || {};
      if (fState.st === 'doing' && OPEN_STATUS.indexOf(it.status) < 0) return false;
      if (fState.st === 'delivered' && it.status !== 'delivered') return false;
      if (fState.st === 'accepted' && it.status !== 'accepted') return false;
      if (fState.st === 'shelved' && it.status !== 'shelved' && it.status !== 'void') return false;
      if (fState.tt === 'fail' && !(Number(t.fail) > 0)) return false;
      if (fState.tt === 'untested' && (Number(t.total) || 0) > 0) return false;
      if (fState.ty !== 'all' && it._ty !== fState.ty) return false;
      return true;
    });
  }
  function fsGroupHTML(label, attr, current, defs) {
    return '<span class="lg-fgroup"><span class="lg-fglabel">' + label + '</span>' + defs.map(d =>
      '<button type="button" class="lg-tlfbtn' + (current === d[0] ? ' active' : '') + '" data-' + attr + '="' + d[0] + '">' +
      d[1] + '<span class="cnt">' + d[2] + '</span></button>').join('') + '</span>';
  }
  // 胶囊组与结果条数按数据刷新；搜索框是静态节点，这里只同步它的值
  function renderFilter() {
    if (!fchipsEl) return;
    const all = (trace && !trace.error && itemsList()) || [];
    if (!all.length) {
      fchipsEl.innerHTML = '';
      fcountEl.textContent = '';
      fActive = false;
      if (fclearEl) fclearEl.hidden = true;
      return;
    }
    const cnt = pred => all.filter(pred).length;
    const shown = filteredItems().length;
    fActive = !!(fState.q || fState.st !== 'all' || fState.tt !== 'all' || fState.ty !== 'all');
    fchipsEl.innerHTML =
      fsGroupHTML('状态', 'lgst', fState.st, [
        ['all', '全部', all.length],
        ['doing', '进行中', cnt(it => OPEN_STATUS.indexOf(it.status) >= 0)],
        ['delivered', '已交付', cnt(it => it.status === 'delivered')],
        ['accepted', '已验收', cnt(it => it.status === 'accepted')],
        ['shelved', '搁置', cnt(it => it.status === 'shelved' || it.status === 'void')]
      ]) +
      fsGroupHTML('测试', 'lgtt', fState.tt, [
        ['all', '不限', all.length],
        ['fail', '有失败', cnt(it => Number((it.tests || {}).fail) > 0)],
        ['untested', '没测过', cnt(it => !(Number((it.tests || {}).total) > 0))]
      ]) +
      fsGroupHTML('类型', 'lgty', fState.ty, [
        ['all', '全部', all.length],
        ['req', '需求', cnt(it => it._ty === 'req')],
        ['bug', '缺陷', cnt(it => it._ty === 'bug')]
      ]);
    fcountEl.textContent = fActive ? ('筛出 ' + shown + ' / ' + all.length + ' 项') : ('共 ' + all.length + ' 项');
    if (fclearEl) fclearEl.hidden = !fActive;
  }
  function clearFilters() {
    fState = { q: '', st: 'all', tt: 'all', ty: 'all' };
    if (qEl) qEl.value = '';
    renderMain();
    renderTestList();
    writeHash();
  }
  // 筛选变化后：只重绘当前页签的那一块，并把条件写回网址
  function applyFilter() {
    if (activeTab === 'tests') renderTestList();
    else renderMain();
    writeHash();
  }
  // 用例清单共用关键字：编号/标题/所属功能点编号任一命中
  function testMatchesQ(t) {
    if (!fState.q) return true;
    const q = fState.q.toLowerCase();
    return (String(t.id || '') + ' ' + String(t.title || '') + ' ' + String(t.req_id || '')).toLowerCase().indexOf(q) >= 0;
  }

  // —— 上次进度信息卡：时间+HEAD 短码+计划文件名+叙事首两非空行；无则「从未」。
  function renderCheckpoint(cp, errMsg) {
    if (errMsg) {
      cpEl.innerHTML = '<div class="lg-error">' + ZB.esc('上次进度读取失败：' + errMsg) + '</div>';
      return;
    }
    if (!cp) {
      cpEl.innerHTML = '<span class="sub">上次进度：还没有记录（zb ledger checkpoint 写入一条）</span>';
      return;
    }
    let narr = '';
    if (cp.parsed && cp.narrative) {
      narr = String(cp.narrative).split(/\r?\n/).map(s => s.trim()).filter(Boolean).slice(0, 2).join(' / ');
    } else if (cp.parsed) {
      narr = '自动续接点（' + (cp.kind || 'auto') + '）';
    } else if (cp.raw) {
      narr = String(cp.raw).slice(0, 120);
    }
    const head = cp.git_head ? String(cp.git_head).slice(0, 8).toLowerCase() : '';
    const plan = cp.plan_path ? String(cp.plan_path).split(/[\\/]/).pop() : '';
    cpEl.innerHTML =
      '<div class="lgcp-head"><span class="pill orange">' + ZB.esc(fmtLocal(cp.ts) || '—') + '</span>' +
      (head ? '<span class="mono lgcp-code" title="' + ZB.esc(cp.git_head) + '">' + ZB.esc(head) + '</span>' : '') +
      (plan ? '<span class="lgcp-plan" title="' + ZB.esc(cp.plan_path) + '"><span class="lg-ell">' + ZB.esc(plan) + '</span></span>' : '') +
      '</div>' +
      (narr ? '<div class="lgcp-narr" title="' + ZB.esc(narr) + '"><span class="lg-ell">' + ZB.esc(narr) + '</span></div>' : '');
  }

  // —— 提交前检查状态条：最近一次全量回归的结果+时间+提交+通过/失败数；无记录=从未运行。
  function renderGate() {
    const data = trace;
    if (!data || data.error) { gateEl.innerHTML = ''; return; }
    const g = data.gate;
    if (!g) {
      gateEl.innerHTML = '<div class="lgcp-head"><span class="lbl">提交前检查</span>' +
        '<span class="pill gray">还没跑过</span></div>';
      return;
    }
    const ok = g.status === 'pass';
    const head = g.commit ? String(g.commit).slice(0, 8).toLowerCase() : '';
    gateEl.innerHTML =
      '<div class="lgcp-head"><span class="lbl">提交前检查</span>' +
      '<span class="pill ' + (ok ? 'green' : 'red') + '">' + (ok ? '通过' : '未通过') + '</span>' +
      '<span class="pill orange">' + ZB.esc(fmtLocal(g.ts) || '—') + '</span>' +
      '<span class="pill green">通过 ' + (Number(g.pass) || 0) + '</span>' +
      '<span class="pill ' + ((Number(g.fail) || 0) > 0 ? 'red' : 'gray') + '">失败 ' + (Number(g.fail) || 0) + '</span>' +
      (head ? '<span class="mono lgcp-code" title="' + ZB.esc(g.commit) + '">' + ZB.esc(head) + '</span>' : '') +
      '</div>';
  }

  async function loadCheckpoint(id) {
    const r = await ZB.api.get('/api/ledger/projects/' + enc(id) + '/checkpoint')
      .catch(e => ({ ok: false, code: 0, data: { error: String(e) } }));
    if (currentId !== id) return; // 已切走：丢弃过期响应
    if (!r.ok) { renderCheckpoint(null, (r.data && r.data.error) || ('HTTP ' + r.code)); return; }
    const cp = (r.data && r.data.checkpoint) || null;
    renderCheckpoint(cp, '');
  }

  // —— 汇总卡五枚（走 statCard 模板：data-count + ZB.anim.countAll 同步直写终值；
  //    动态 innerHTML 插入的卡不带 .enter）。
  function renderStats() {
    const t = trace || {};
    const c = t.counts || {};
    const reqs = t.reqs || [];
    const bugs = t.bugs || [];
    const tests = t.tests || [];
    const runs = t.runs || [];
    const openReqs = reqs.filter(x => OPEN_STATUS.indexOf(x.status) >= 0).length;
    const passTests = tests.filter(x => x.status === 'pass').length;
    const failTests = tests.filter(x => x.status === 'fail').length;
    const lastRun = runs.length ? runs[runs.length - 1] : null;
    const rounds = Number(c.rounds) || runs.length;
    let roundExtra = '还没有测试轮次';
    if (lastRun) {
      const lrPass = Number(lastRun.pass) || 0;
      const lrFail = Number(lastRun.fail) || 0;
      const lrTotal = Number(lastRun.total) || 0;
      const lrExec = lrPass + lrFail;
      roundExtra = (lrExec === 0)
        ? ('最近一轮 ' + lrTotal + ' 个用例待人工验证')
        : ('最近一轮通过 ' + lrPass + '/' + lrExec);
    }
    statsEl.innerHTML =
      statCard({ label: '功能点', value: Number(c.reqs) || reqs.length,
        extra: ZB.esc('进行中 ' + openReqs + ' · 缺陷 ' + (Number(c.bugs) || bugs.length)) }) +
      statCard({ label: '测试用例', value: Number(c.tests) || tests.length,
        extra: ZB.esc('通过 ' + passTests + ' · 失败 ' + failTests) }) +
      statCard({ label: '测试轮次', value: rounds,
        extra: ZB.esc(roundExtra) }) +
      statCard({ label: '关联提交', value: Number(c.commits) || 0,
        tip: '标题里带功能点/缺陷记号的去重提交数（按 git 历史补全，含合并提交）',
        extra: ZB.esc('提交标题里带 REQ/BUG 记号的') }) +
      statCard({ label: '待处理留言', value: Number(c.intakes_open) || 0,
        tip: '你在对话里提的、还没落实成需求或用例的点',
        extra: ZB.esc('会话结束会提醒落实') });
    ZB.anim.countAll(statsEl); // 同步直写终值（无 rAF 依赖）
  }

  function renderChips() {
    const list = eligibleProjects();
    if (!list.length) {
      chipsEl.innerHTML = '<span class="sub">还没有台账数据</span>';
      return;
    }
    chipsEl.innerHTML = list.map(p => {
      const cls = 'lg-chip' + (p.id === currentId ? ' active' : '');
      const total = (Number(p.reqs_total) || 0) + (Number(p.bugs_total) || 0);
      const badge = p.error ? '<span class="pill gray">错误</span>'
        : '<span class="pill cyan" title="功能点 + 缺陷">' + total + '</span>' +
          ((Number(p.tests_fail) || 0) > 0 ? '<span class="pill red" title="失败用例数">✗' + (Number(p.tests_fail) || 0) + '</span>' : '') +
          ((Number(p.intakes_open) || 0) > 0 ? '<span class="pill orange" title="待处理用户点">点' + (Number(p.intakes_open) || 0) + '</span>' : '');
      return '<button type="button" class="' + cls + '" data-id="' + ZB.esc(p.id) + '" title="' + ZB.esc(p.root || p.id) + '">' +
        ZB.esc(shortRoot(p.root)) + (p.orphan ? ' ⚠' : '') + ' ' + badge + '</button>';
    }).join('');
  }

  // —— 主表「功能点 × 测试轮次」 ——
  function resultIndex() {
    const idx = {};
    const results = (trace && trace.results) || [];
    for (const r of results) {
      const k = r.round + '|' + r.req_id;
      if (!idx[k]) idx[k] = { total: 0, pass: 0, fail: 0 };
      idx[k].total++;
      if (r.status === 'pass') idx[k].pass++;
      else if (r.status === 'fail') idx[k].fail++;
    }
    return idx;
  }
  function dotHTML(stat, roundNo) {
    if (!stat) {
      return '<span class="lg-roundcell" title="第 ' + roundNo + ' 轮：该轮未执行此功能点"><span class="lg-dot none"></span><span class="lg-dotnum lg-muted">—</span></span>';
    }
    const fail = stat.total - stat.pass;
    const exec = stat.pass + stat.fail;
    let cls = 'ok', label = '全部通过';
    if (fail > 0 && stat.pass > 0) { cls = 'part'; label = '部分失败'; }
    else if (fail > 0) { cls = 'bad'; label = '全部失败'; }
    return '<span class="lg-roundcell" title="第 ' + roundNo + ' 轮 ' + label + '：通过 ' + stat.pass + '/' + exec + '">' +
      '<span class="lg-dot ' + cls + '"></span><span class="lg-dotnum">' + stat.pass + '/' + exec + '</span></span>';
  }

  function renderRoundBar(allRuns, runs, start, end, win) {
    if (!allRuns.length) { roundBarEl.innerHTML = ''; return; }
    const canOlder = start > 0;
    const canNewer = roundBack > 0;
    const info = !runs.length ? ('当前筛选下没有轮次 · 共 ' + allRuns.length + ' 轮')
      : (win.length ? ('第 ' + win[0].round + '–' + win[win.length - 1].round + ' 轮 · 共 ' + runs.length + ' 轮') : '');
    roundBarEl.innerHTML = '<div class="lg-roundctl">' +
      '<span class="lg-roundinfo">' + ZB.esc(info) + '</span>' +
      '<button type="button" class="btn ghost sm" data-act="older"' + (canOlder ? '' : ' disabled') + ' title="查看更早轮次">‹ 更早</button>' +
      '<button type="button" class="btn ghost sm" data-act="newer"' + (canNewer ? '' : ' disabled') + ' title="回到更新轮次">更新 ›</button>' +
      '<button type="button" class="btn ghost sm lg-toggle' + (onlyFull ? ' active' : '') + '" data-act="onlyfull" aria-pressed="' + (onlyFull ? 'true' : 'false') + '" title="历史推算的轮次范围未知，不计入全量">只看全量轮次</button>' +
      '</div>';
  }

  function renderMain() {
    renderGate();
    renderFilter();
    if (!currentId) return;
    if (!trace) {
      roundBarEl.innerHTML = '';
      mainTableEl.innerHTML = '<div class="skeleton" style="height:220px"></div>';
      return;
    }
    const items = filteredItems();
    if (trace.error) {
      roundBarEl.innerHTML = '';
      mainTableEl.innerHTML = '<div class="empty">' + emptySVG('search') +
        '<p>台账读取失败：' + ZB.esc(trace.error) + '</p></div>';
      return;
    }
    if (!itemsList().length) {
      roundBarEl.innerHTML = '';
      mainTableEl.innerHTML = '<div class="empty">' + emptySVG('doc') +
        '<p>这个项目还没有功能点<br>zb ledger add-req 开项后此表自动填充</p></div>';
      return;
    }
    if (!items.length) {
      // 有数据但筛选后为空：给出路（清除按钮走页面内按钮，不用原生弹窗）
      roundBarEl.innerHTML = '';
      mainTableEl.innerHTML = '<div class="empty">' + emptySVG('search') +
        '<p>没有符合筛选条件的功能点</p>' +
        '<button type="button" class="btn sm" data-lgclear="1">清除筛选</button></div>';
      return;
    }
    const allRuns = trace.runs || [];
    const runs = onlyFull ? allRuns.filter(r => r.scope === 'full') : allRuns;
    if (roundBack > 0 && roundBack > runs.length - 1) roundBack = Math.max(0, runs.length - 1);
    const end = Math.max(0, runs.length - roundBack);
    const idx = resultIndex();
    const noRounds = !allRuns.length
      ? '<div class="lg-norounds">还没有测试轮次（zb trace run 执行后此表自动填充）</div>'
      : (!runs.length ? '<div class="lg-norounds">只看全量轮次下没有轮次（取消勾选可看全部）</div>' : '');

    function paint(win) {
      // 表头两行：第一行「第 N 轮 + 短提交号」、第二行时间 + 触发来源单字标记。
      // 时间与提交号放同一行在轮次列里放不下（实测需 153px），相邻列会叠字。
      const roundHead = win.map(r => {
        const mark = TRIG_MARK[r.trigger] || '';
        const trigTip = r.trigger_label || r.trigger || '';
        const ts = fmtLocal(r.ts);
        return '<th class="lgc-round"><div class="lg-rh1">第 ' + (Number(r.round) || 0) + ' 轮' +
          '<span class="lg-rhsha" title="' + ZB.esc(r.commit || '') + '">' + ZB.esc(runShort(r.commit)) + '</span></div>' +
          '<div class="lg-rh2" title="' + ZB.esc(ts + (trigTip ? ' · ' + trigTip : '')) + '">' + ZB.esc(ts) +
          (mark ? '<span class="lg-rhtrig" title="' + ZB.esc(trigTip) + '">' + mark + '</span>' : '') +
          '</div></th>';
      }).join('');
      const thead = '<thead><tr>' +
        '<th class="lgc-item">功能点</th><th class="lgc-status">状态</th><th class="lgc-tests">用例</th>' +
        '<th class="lgc-commit">关联提交</th><th class="lgc-change">最近变化</th>' + roundHead +
        '</tr></thead>';
      const rows = items.map(it => {
        const t = it.tests || {};
        const tTotal = Number(t.total) || 0, tPass = Number(t.pass) || 0;
        const lc = it.last_commit;
        const lch = it.last_change;
        const sel = it.id === selectedReq;
        const chTitle = lch ? (fmtLocal(lch.ts) + ' ' + (lch.text || '')) : '';
        const commitCell = lc
          ? '<span class="mono" title="' + ZB.esc((lc.sha || '') + ' ' + (lc.subject || '')) + '">' + ZB.esc(runShort(lc.short || lc.sha)) + '</span>' +
            '<span class="lg-subcnt"> · ' + (Number(it.commit_count) || 0) + '</span>'
          : '<span class="lg-muted">—</span>';
        const changeCell = lch
          ? '<div class="lg-chgcell"><span class="mono lg-chg-ts">' + ZB.esc(fmtLocal(lch.ts)) + '</span>' +
            '<span class="lg-ell">' + ZB.esc(lch.text || '') + '</span></div>'
          : '<span class="lg-muted">—</span>';
        const roundCells = win.map(r => '<td class="lgc-round">' + dotHTML(idx[r.round + '|' + it.id], r.round) + '</td>').join('');
        return '<tr class="lg-mainrow' + (sel ? ' sel' : '') + '" tabindex="-1" data-req="' + ZB.esc(it.id) + '">' +
          '<td class="lgc-item"><div class="lg-itemcell"><span class="mono lg-reqid">' + ZB.esc(it.id) + '</span>' +
          '<span class="lg-ell" title="' + ZB.esc(it.title || '') + '">' + ZB.esc(it.title || '') + '</span></div></td>' +
          '<td class="lgc-status">' + pillOf(it) + '</td>' +
          '<td class="lgc-tests mono" title="' + ZB.esc(testsCellTitle(it.id, tPass, tTotal)) + '">' + tPass + '/' + tTotal + '</td>' +
          '<td class="lgc-commit">' + commitCell + '</td>' +
          '<td class="lgc-change" title="' + ZB.esc(chTitle) + '">' + changeCell + '</td>' +
          roundCells + '</tr>';
      }).join('');
      const tableCls = 'lgtable lgmaintable' + (win.length ? ' lg-hasrounds' : '');
      mainTableEl.innerHTML = noRounds +
        '<div class="lg-tscroll"><table class="' + tableCls + '">' + thead + '<tbody>' + rows + '</tbody></table></div>';
    }

    // 窗口自适应（REQ-019 分组改造）：N = 容器宽度里放得下的轮次数（扣五列余宽 ÷
    // 单轮列宽，向下取整，最少 MIN_ROUNDS）；放不下才横滚（首列吸左），更早用「‹ 更早」翻。
    const avail = mainTableEl.clientWidth;
    const n = roundWindowForWidth(avail);
    const start = Math.max(0, end - n);
    const win = runs.slice(start, end);
    paint(win);
    lgAlignRounds(mainTableEl);
    renderRoundBar(allRuns, runs, start, end, win);
  }

  // —— 详情卡：变化记录 + 用例 × 轮次矩阵 ——
  // 说明行：详情/交付物/来源/用例数（只列非空项；接口二 req 缺字段时整行不显示）
  function detailDescHTML() {
    const rq = detail && !detail.error && detail.req;
    if (!rq) return '';
    const parts = [];
    if (rq.detail) parts.push('详情：' + rq.detail);
    if (rq.deliverable) parts.push('交付物：' + rq.deliverable);
    if (rq.source) parts.push('来源：' + rq.source);
    const tt = rq.tests || {};
    const total = Number(tt.total) || 0;
    if (total > 0) parts.push('用例 ' + (Number(tt.pass) || 0) + '/' + total + '（自动 ' + (Number(tt.auto) || 0) + ' · 人工 ' + (Number(tt.manual) || 0) + '）');
    if (!parts.length) return '';
    const full = parts.join(' · ');
    const spans = parts.map(p =>
      '<span class="lg-dhead-descitem" title="' + ZB.esc(p) + '">' + ZB.esc(p) + '</span>').join('');
    return '<div class="lg-dhead-desc" title="' + ZB.esc(full) + '">' + spans + '</div>';
  }

  function renderDetail() {
    if (!selectedReq) { detailEl.hidden = true; return; }
    detailEl.hidden = false;
    const it = itemsList().find(x => x.id === selectedReq) || { id: selectedReq, title: '', status: '' };
    detailHeadEl.innerHTML =
      '<div class="lg-dhead-left">' +
      '<div class="lg-dhead-top">' +
      '<span class="mono lg-detail-id">' + ZB.esc(it.id) + '</span>' +
      '<h2 class="lg-detail-title" title="' + ZB.esc(it.title || '') + '">' + ZB.esc(it.title || '') + '</h2>' +
      (it.status ? pillOf(it) : '') +
      '</div>' +
      detailDescHTML() +
      '</div>' +
      '<button type="button" class="btn ghost sm" data-copy="' + ZB.esc(it.id) + '">复制编号</button>';
    if (!detail) {
      changesEl.innerHTML = '<div class="skeleton" style="height:160px"></div>';
      matrixEl.innerHTML = '<div class="skeleton" style="height:160px"></div>';
      matrixOutEl.innerHTML = '';
      commitListEl.innerHTML = '<div class="skeleton" style="height:120px"></div>';
      return;
    }
    if (detail.error) {
      const msg = '<div class="lg-error">' + ZB.esc('读取功能点详情失败：' + detail.error) + '</div>';
      changesEl.innerHTML = msg;
      matrixEl.innerHTML = '';
      matrixOutEl.innerHTML = '';
      commitListEl.innerHTML = '';
      return;
    }
    renderChanges(detail.changes || []);
    renderMatrix(detail.tests || [], detail.rounds || []);
    renderCommits(detail.commits || []);
  }

  // —— 关联提交表（通栏）：时间/提交/标题/当时状态/用例通过/改动文件 ——
  function renderCommits(commits) {
    const list = (commits || []).slice().sort((a, b) => {
      const ta = String(a.ts || ''), tb = String(b.ts || '');
      return ta < tb ? 1 : (ta > tb ? -1 : 0);
    });
    if (!list.length) {
      commitListEl.innerHTML = '<div class="empty"><p>还没有关联提交（提交标题里带上 REQ/BUG 记号会自动关联）</p></div>';
      return;
    }
    const rows = list.map(c => {
      const files = Array.isArray(c.files) ? c.files : [];
      const statusAt = c.via === 'git' ? '' : String(c.status_at || '');
      const stLabel = statusAt ? ((ST[statusAt] && ST[statusAt][0]) || statusAt) : '—';
      const tp = Number(c.tests_pass), tt = Number(c.tests_total);
      const passLabel = tp >= 0 ? (tp + ' / ' + (tt >= 0 ? tt : 0)) : '—';
      const filesLabel = files.length ? (files.length + ' 个') : '—';
      const short = c.short || runShort(c.sha);
      return '<tr>' +
        '<td class="mono lgcm-time">' + ZB.esc(fmtLocal(c.ts)) + '</td>' +
        '<td class="mono lgcm-sha" title="' + ZB.esc(c.sha || '') + '">' + ZB.esc(runShort(short)) + '</td>' +
        '<td class="lgcm-subj" title="' + ZB.esc(c.subject || '') + '"><span class="lg-ell">' + ZB.esc(c.subject || '—') + '</span></td>' +
        '<td class="lgcm-status">' + ZB.esc(stLabel) + '</td>' +
        '<td class="mono lgcm-tests">' + ZB.esc(passLabel) + '</td>' +
        '<td class="lgcm-files" title="' + ZB.esc(files.join('\n')) + '">' + ZB.esc(filesLabel) + '</td>' +
        '</tr>';
    }).join('');
    commitListEl.innerHTML = '<table class="lgtable lgcommittable"><thead><tr>' +
      '<th class="lgcm-time">时间</th><th class="lgcm-sha">提交</th><th class="lgcm-subj">标题</th>' +
      '<th class="lgcm-status">当时状态</th><th class="lgcm-tests">用例通过</th><th class="lgcm-files">改动文件</th>' +
      '</tr></thead><tbody>' + rows + '</tbody></table>';
  }

  function renderChanges(changes) {
    if (!changes.length) {
      changesEl.innerHTML = '<div class="empty"><p>还没有变化记录</p></div>';
      return;
    }
    changesEl.innerHTML = '<table class="lgtable lgchangetable"><thead><tr>' +
      '<th class="lgcc-time">时间</th><th class="lgcc-kind">类型</th><th class="lgcc-round">轮次</th>' +
      '<th class="lgcc-commit">提交</th><th>变化</th></tr></thead><tbody>' +
      changes.map(c => {
        const ct = stripKindLabel(c.label || c.kind, c.text);
        return '<tr>' +
          '<td class="mono">' + ZB.esc(fmtLocal(c.ts)) + '</td>' +
          '<td title="' + ZB.esc(c.label || c.kind || '') + '"><span class="lg-ell">' + ZB.esc(c.label || c.kind || '') + '</span></td>' +
          '<td class="mono">' + (Number(c.round) > 0 ? ('第 ' + c.round + ' 轮') : '—') + '</td>' +
          '<td class="mono" title="' + ZB.esc(c.commit || '') + '">' + ZB.esc(c.commit ? runShort(c.commit) : '—') + '</td>' +
          '<td title="' + ZB.esc(ct) + '"><span class="lg-ell">' + ZB.esc(ct) + '</span></td></tr>';
      }).join('') +
      '</tbody></table>';
  }

  // 类型列已写明「提交/新建用例/续接点…」，正文开头若重复同一类型词则去掉
  // （「提交 提交 a42f179…」「续接点 续接点：…」读起来啰嗦）。仅当类型词后面紧跟
  // 空格或冒号才剪（「提交人自测通过」这类正文以类型词开头的不能剪）；去完为空保留原文。
  function stripKindLabel(label, text) {
    const t = String(text || ''), l = String(label || '').trim();
    if (!l || !t.startsWith(l)) return t;
    const rest = t.slice(l.length);
    if (!/^[\s:：]/.test(rest)) return t;
    const stripped = rest.replace(/^[\s:：]+/, '');
    return stripped || t;
  }

  function mcellHTML(res) {
    if (!res) return '<span class="lg-mcell none" title="未执行">—</span>';
    const map = { pass: ['✓', 'ok', '通过'], fail: ['✗', 'bad', '失败'], blocked: ['!', 'warn', '阻塞'] };
    const m = map[res.status] || ['?', 'warn', res.status || '未知'];
    return '<span class="lg-mcell ' + m[1] + '" title="' + ZB.esc(m[2]) + '">' + m[0] + '</span>';
  }

  function renderMatrix(tests, rounds) {
    if (!tests.length) {
      matrixEl.innerHTML = '<div class="empty"><p>这个功能点还没有用例</p></div>';
      matrixOutEl.innerHTML = '';
      return;
    }
    if (!rounds.length) {
      matrixEl.innerHTML = '<div class="empty"><p>还没有测试轮次</p></div>';
      matrixOutEl.innerHTML = '';
      return;
    }
    const shown = rounds.slice(-matrixCols);
    const hidden = rounds.length - shown.length;
    const head = '<thead><tr><th class="lgm-test">用例</th>' + shown.map(r =>
      '<th class="lgm-round"><div class="lg-rh1">第 ' + (Number(r.round) || 0) + ' 轮</div>' +
      '<div class="lg-rh2" title="' + ZB.esc(fmtLocal(r.ts) + ' · ' + (r.trigger_label || '')) + '">' + ZB.esc(fmtLocal(r.ts)) + '</div></th>').join('') +
      '</tr></thead>';
    const body = tests.map(t => {
      const cells = shown.map(r => {
        const res = (r.results || []).find(x => x.test_id === t.id);
        const selCls = (cellSel && cellSel.testId === t.id && cellSel.roundId === r.id) ? ' sel' : '';
        const tip = '第 ' + (Number(r.round) || 0) + ' 轮 ' + t.id + '：' + (res ? (res.status || '') : '未执行');
        return '<td class="lgm-cell' + selCls + '" data-mt="' + ZB.esc(t.id + '|' + r.id) + '" title="' + ZB.esc(tip) + '">' +
          mcellHTML(res) + '</td>';
      }).join('');
      return '<tr><td class="lgm-test"><div class="lg-mtcellwrap"><span class="mono lg-reqid">' + ZB.esc(t.id) + '</span>' +
        '<span class="lg-ell" title="' + ZB.esc(t.title || '') + '">' + ZB.esc(t.title || '') + '</span></div>' +
        '<div class="lg-mt-pill">' + pillRaw(t.status) + '</div></td>' + cells + '</tr>';
    }).join('');
    let more = '';
    if (hidden > 0) {
      more = '<button type="button" class="btn ghost sm" data-mact="more">展开更早轮次（还有 ' + hidden + ' 轮）</button>';
    }
    if (matrixCols > MATRIX_COLS) {
      more += '<button type="button" class="btn ghost sm" data-mact="collapse">收起</button>';
    }
    matrixEl.innerHTML = '<div class="lg-tscroll"><table class="lgtable lgmatrix">' + head + '<tbody>' + body + '</tbody></table></div>' +
      (more ? '<div class="lg-matrix-more">' + more + '</div>' : '');
    lgAlignRounds(matrixEl);
    renderMatrixOut(rounds);
  }

  function renderMatrixOut(rounds) {
    if (!cellSel) {
      matrixOutEl.innerHTML = '<div class="lg-mout-hint">点击上方格子查看该次测试输出</div>';
      return;
    }
    const r = rounds.find(x => x.id === cellSel.roundId);
    const res = r && (r.results || []).find(x => x.test_id === cellSel.testId);
    if (!r || !res) {
      matrixOutEl.innerHTML = '<div class="lg-mout-head"><span class="lg-muted">该轮未执行此用例</span></div>';
      return;
    }
    matrixOutEl.innerHTML =
      '<div class="lg-mout-head"><span class="mono">' + ZB.esc(res.test_id) + '</span>' +
      pillRaw(res.status) +
      '<span class="lg-mout-meta">第 ' + (Number(r.round) || 0) + ' 轮 · ' + ZB.esc(fmtLocal(r.ts)) +
      ' · ' + ZB.esc(r.trigger_label || '') + ' · ' + (Number(res.duration_ms) || 0) + ' ms · rc=' + (Number(res.rc) || 0) + '</span></div>' +
      '<pre class="lg-mout-pre">' + ZB.esc(res.output || '（无输出）') + '</pre>';
  }

  // —— 用例清单（REQ-019 增量）：每个用例验证哪个功能点、判定标准、最近结果 ——
  // 排序键：REQ 在前 BUG 在后，各自按编号升序；再按用例编号升序。
  function itemSortKey(id) {
    const m = /^([A-Za-z]+)-(\d+)$/.exec(String(id || ''));
    return { grp: m && m[1].toUpperCase() === 'REQ' ? 0 : 1, num: m ? Number(m[2]) : 0, raw: String(id || '') };
  }
  function testSortNum(id) {
    const m = /-(\d+)$/.exec(String(id || ''));
    return m ? Number(m[1]) : 0;
  }
  function testsOfReq(reqId) {
    return ((trace && trace.tests) || []).filter(t => t.req_id === reqId).slice().sort((a, b) => {
      const na = testSortNum(a.id), nb = testSortNum(b.id);
      if (na !== nb) return na - nb;
      return String(a.id || '') < String(b.id || '') ? -1 : (String(a.id || '') > String(b.id || '') ? 1 : 0);
    });
  }
  // 主表「用例」列 title：首行通过/总数，随后每行一个「TC-xxx 标题」
  function testsCellTitle(reqId, tPass, tTotal) {
    const lines = ['通过 ' + tPass + ' / 共 ' + tTotal];
    testsOfReq(reqId).forEach(t => lines.push(String(t.id || '') + ' ' + String(t.title || '')));
    return lines.join('\n');
  }

  function renderTestFilter() {
    const tests = (trace && trace.tests) || [];
    if (!tests.length) { testsFilterEl.innerHTML = ''; return; }
    let fail = 0, pending = 0, manual = 0;
    tests.forEach(t => {
      if (t.status === 'fail') fail++;
      if (t.status !== 'pass' && t.status !== 'fail') pending++;
      if (t.kind === 'manual') manual++;
    });
    const defs = [
      ['all', '全部', tests.length],
      ['fail', '未通过', fail],
      ['pending', '待验证', pending],
      ['manual', '仅人工', manual]
    ];
    testsFilterEl.innerHTML = defs.map(d =>
      '<button type="button" class="lg-tlfbtn' + (testFilter === d[0] ? ' active' : '') +
      '" data-testfilter="' + d[0] + '">' + d[1] + '<span class="cnt">' + d[2] + '</span></button>').join('');
  }

  function renderTestList() {
    renderTestFilter();
    renderFilter();
    if (!currentId) {
      testListEl.innerHTML = '<div class="empty">' + emptySVG('doc') +
        '<p>还没有台账数据</p></div>';
      return;
    }
    if (!trace) {
      testListEl.innerHTML = '<div class="skeleton" style="height:180px"></div>';
      return;
    }
    if (trace.error) {
      testListEl.innerHTML = '<div class="empty">' + emptySVG('search') +
        '<p>台账读取失败：' + ZB.esc(trace.error) + '</p></div>';
      return;
    }
    const all = (trace.tests || []).slice();
    if (!all.length) {
      testListEl.innerHTML = '<div class="empty">' + emptySVG('doc') +
        '<p>还没有用例<br>zb trace add-test 登记后此表自动填充</p></div>';
      return;
    }
    let list = all.filter(testMatchesQ);
    if (testFilter === 'fail') list = list.filter(t => t.status === 'fail');
    else if (testFilter === 'pending') list = list.filter(t => t.status !== 'pass' && t.status !== 'fail');
    else if (testFilter === 'manual') list = list.filter(t => t.kind === 'manual');
    if (!list.length) {
      testListEl.innerHTML = '<div class="empty"><p>当前筛选下没有用例</p></div>';
      return;
    }
    const titleOf = {};
    itemsList().forEach(it => { titleOf[it.id] = it.title || ''; });
    list.sort((a, b) => {
      const ia = itemSortKey(a.req_id), ib = itemSortKey(b.req_id);
      if (ia.grp !== ib.grp) return ia.grp - ib.grp;
      if (ia.num !== ib.num) return ia.num - ib.num;
      if (ia.raw !== ib.raw) return ia.raw < ib.raw ? -1 : 1;
      const na = testSortNum(a.id), nb = testSortNum(b.id);
      if (na !== nb) return na - nb;
      return String(a.id || '') < String(b.id || '') ? -1 : (String(a.id || '') > String(b.id || '') ? 1 : 0);
    });
    const thead = '<thead><tr>' +
      '<th class="lgt-tc">用例</th><th class="lgt-req">所属功能点</th><th class="lgt-title">验证什么</th>' +
      '<th class="lgt-expect">判定标准</th><th class="lgt-kind">类型</th><th class="lgt-status">最近结果</th>' +
      '<th class="lgt-round">最近轮次</th><th class="lgt-commit">最近提交</th><th class="lgt-run">最近执行</th>' +
      '</tr></thead>';
    const rows = list.map(t => {
      const rid = t.req_id || '';
      const reqLink = rid
        ? '<button type="button" class="lg-reqlink mono" data-tl-req="' + ZB.esc(rid) + '" title="查看 ' + ZB.esc(rid) + '">' + ZB.esc(rid) + '</button>'
        : '<span class="lg-muted">—</span>';
      const reqTitle = rid ? (titleOf[rid] || '') : '';
      const titleTip = String(t.title || '') + (t.cmd ? '\n' + String(t.cmd) : '');
      const kindLabel = t.kind === 'auto' ? '自动' : (t.kind === 'manual' ? '人工' : (t.kind || '—'));
      const roundNo = Number(t.last_round) || 0;
      const commit = t.last_commit || '';
      return '<tr>' +
        '<td class="mono lgt-tc">' + ZB.esc(t.id || '—') + '</td>' +
        '<td class="lgt-req"><div class="lgtestreqcell">' + reqLink +
          '<span class="lg-ell" title="' + ZB.esc(reqTitle) + '">' + ZB.esc(reqTitle || '—') + '</span></div></td>' +
        '<td class="lgt-title" title="' + ZB.esc(titleTip) + '"><span class="lg-ell">' + ZB.esc(t.title || '—') + '</span></td>' +
        '<td class="mono lgt-expect" title="' + ZB.esc(t.expect || '') + '"><span class="lg-ell">' + ZB.esc(t.expect || '—') + '</span></td>' +
        '<td class="lgt-kind">' + ZB.esc(kindLabel) + '</td>' +
        '<td class="lgt-status">' + pillRaw(t.status || 'pending') + '</td>' +
        '<td class="mono lgt-round">' + (roundNo > 0 ? ('第 ' + roundNo + ' 轮') : '—') + '</td>' +
        '<td class="mono lgt-commit" title="' + ZB.esc(commit) + '">' + ZB.esc(commit ? runShort(commit) : '—') + '</td>' +
        '<td class="mono lgt-run">' + ZB.esc(fmtLocal(t.last_run)) + '</td>' +
        '</tr>';
    }).join('');
    testListEl.innerHTML = '<table class="lgtable lgtesttable">' + thead + '<tbody>' + rows + '</tbody></table>';
  }

  function selectReq(reqId, opener) {
    if (!reqId) return;
    if (!itemsList().some(x => x.id === reqId)) return;
    selectedReq = reqId;
    detail = null;
    matrixCols = MATRIX_COLS;
    cellSel = null;
    openerEl = opener || null;
    lastFocusReq = reqId;
    writeHash();
    renderMain();
    openDetail();
    loadDetail();
  }

  // 详情弹窗：打开=显示固定层（无动画），关闭后焦点回到触发行/按钮
  function openDetail() {
    if (!selectedReq || !modalEl) return;
    modalEl.hidden = false;
    renderDetail();
    const closeBtn = document.getElementById('lg-modal-close');
    if (closeBtn) closeBtn.focus({ preventScroll: true });
  }
  function closeDetail() {
    if (!modalEl || modalEl.hidden) return;
    const req = selectedReq || lastFocusReq;
    selectedReq = null;
    detail = null;
    modalEl.hidden = true;
    writeHash();
    renderMain();
    renderDetail();
    const op = openerEl;
    openerEl = null;
    if (op && op.isConnected && op.offsetParent !== null) {
      op.focus({ preventScroll: true });
      return;
    }
    const rows = mainTableEl.querySelectorAll('tr.lg-mainrow');
    for (let i = 0; i < rows.length; i++) {
      if (rows[i].getAttribute('data-req') === req) {
        rows[i].focus({ preventScroll: true });
        return;
      }
    }
  }

  async function loadDetail() {
    if (!currentId || !selectedReq) return;
    const id = currentId, req = selectedReq;
    const my = ++detailSeq;
    const r = await ZB.api.get('/api/ledger/projects/' + enc(id) + '/trace/reqs/' + enc(req))
      .catch(e => ({ ok: false, code: 0, data: { error: String(e) } }));
    if (my !== detailSeq || currentId !== id || selectedReq !== req) return; // 过期响应丢弃
    if (!r.ok) {
      detail = { error: (r.data && r.data.error) || ('HTTP ' + r.code) };
    } else {
      detail = r.data || { error: '空响应' };
    }
    renderDetail();
  }

  // —— 项目时间线 ——
  function renderTimelineFilter() {
    const kinds = (trace && trace.kinds) || [];
    if (!kinds.length) { tlFilterEl.innerHTML = ''; return; }
    const total = kinds.reduce((a, k) => a + (Number(k.count) || 0), 0);
    const allBtn = '<button type="button" class="lg-tlfbtn' + (!tlKinds.length ? ' active' : '') + '" data-tlkind="">全部<span class="cnt">' + total + '</span></button>';
    tlFilterEl.innerHTML = allBtn + kinds.map(k => {
      const active = tlKinds.length === 1 && tlKinds[0] === k.kind;
      const tip = TL_KIND_TIP[k.kind] || '';
      return '<button type="button" class="lg-tlfbtn' + (active ? ' active' : '') + '" data-tlkind="' + ZB.esc(k.kind) + '"' +
        (tip ? ' title="' + ZB.esc(tip) + '"' : '') + '>' +
        ZB.esc(k.label || k.kind) + '<span class="cnt">' + (Number(k.count) || 0) + '</span></button>';
    }).join('');
  }

  function tlItemHTML(it) {
    const color = TL_COLOR[it.kind] || 'gray';
    const rawIds = (Array.isArray(it.item_ids) && it.item_ids.length) ? it.item_ids : (it.item_id ? [it.item_id] : []);
    // 只给当前项目功能点/缺陷清单里真实存在的编号渲染可点胶囊（防 TC-xxx/英文短名死链接）
    const knownIds = new Set(itemsList().map(x => x && x.id).filter(Boolean));
    const ids = rawIds.filter(x => knownIds.has(x));
    const seqKey = String(it.seq != null ? it.seq : '');
    const expanded = tlExpanded.has(seqKey);
    const shownIds = (expanded || ids.length <= 3) ? ids : ids.slice(0, 3);
    const links = shownIds.map(x => '<button type="button" class="lg-reqlink mono" data-tl-req="' + ZB.esc(x) + '" title="查看 ' + ZB.esc(x) + '">' + ZB.esc(x) + '</button>').join('');
    const moreN = ids.length - shownIds.length;
    const moreChip = moreN > 0
      ? '<button type="button" class="lg-reqlink lg-reqmore mono" data-tl-expand="' + ZB.esc(seqKey) + '" title="' + ZB.esc(ids.join(' ')) + '">+' + moreN + '</button>'
      : '';
    const roundChip = Number(it.round) > 0 ? '<span class="pill cyan lg-tl-round">第 ' + it.round + ' 轮</span>' : '';
    const commitChip = it.commit ? '<span class="mono lg-tl-commit" title="' + ZB.esc(it.commit) + '">' + ZB.esc(runShort(it.commit)) + '</span>' : '';
    const text = stripKindLabel(it.label || it.kind, it.text);
    return '<li class="lg-tl-item">' +
      '<span class="lg-tl-dot c-' + color + '"></span>' +
      '<span class="lg-tl-time mono">' + ZB.esc(fmtLocal(it.ts)) + '</span>' +
      '<span class="lg-tl-kind">' + ZB.esc(it.label || it.kind || '') + '</span>' +
      '<span class="lg-tl-text lg-ell" title="' + ZB.esc(text) + '">' + ZB.esc(text) + '</span>' +
      '<span class="lg-tl-meta">' + roundChip + commitChip + links + moreChip + '</span>' +
      '</li>';
  }

  function renderTimeline() {
    if (tlLoading && !tlItems.length) {
      tlListEl.innerHTML = '<div class="skeleton" style="height:180px"></div>';
    } else if (!tlItems.length) {
      tlListEl.innerHTML = '<div class="empty">' + emptySVG('doc') +
        '<p>' + (currentId ? '这个项目还没有时间线记录' : '还没有台账数据') + '</p></div>';
    } else {
      tlListEl.innerHTML = '<ul class="lg-tllist">' + tlItems.map(tlItemHTML).join('') + '</ul>';
    }
    if (tlMore) {
      tlMoreEl.innerHTML = '<button type="button" class="btn ghost sm" data-tlmore="1"' + (tlLoading ? ' disabled' : '') + '>' +
        (tlLoading ? '加载中…' : '加载更多') + '</button>';
    } else if (tlItems.length) {
      tlMoreEl.innerHTML = '<span class="sub">已显示全部 ' + tlItems.length + ' 条</span>';
    } else {
      tlMoreEl.innerHTML = '';
    }
  }

  async function loadTimeline(reset) {
    if (!currentId) { tlItems = []; tlMore = false; renderTimeline(); return; }
    const id = currentId;
    const my = ++tlSeq;
    if (reset) { tlItems = []; tlMore = false; tlCursorTs = ''; tlCursorSeq = 0; }
    tlLoading = true;
    renderTimeline();
    let url = '/api/ledger/projects/' + enc(id) + '/trace/timeline?limit=' + TL_LIMIT;
    if (tlKinds.length) url += '&kinds=' + enc(tlKinds.join(','));
    const lastSeq = (!reset && tlItems.length) ? (Number(tlItems[tlItems.length - 1].seq) || 0) : 0;
    // 加载更多优先用上页响应给的时间游标（接口按 ts 倒序，补记提交入库晚但时间早，
    // 不能拿条目 seq 自己推游标）；响应没给游标（旧后端/旧 mock）时退回现行 before_seq。
    if (!reset) {
      if (tlCursorTs) url += '&before_ts=' + enc(tlCursorTs);
      if (tlCursorSeq > 0) url += '&before_seq=' + tlCursorSeq;
      else if (!tlCursorTs && lastSeq > 0) url += '&before_seq=' + lastSeq;
    }
    const r = await ZB.api.get(url).catch(e => ({ ok: false, code: 0, data: { error: String(e) } }));
    if (my !== tlSeq || currentId !== id) return; // 过期响应丢弃
    tlLoading = false;
    if (!r.ok) {
      apiFail('时间线读取失败', r);
      tlErrShown = true;
      tlMore = false;
      renderTimeline();
      return;
    }
    const data = r.data || {};
    if (data.error) {
      apiFail('时间线读取失败', { data: data });
      tlErrShown = true;
    } else if (tlErrShown) {
      setError('');
      tlErrShown = false;
    }
    const items = data.items || [];
    tlItems = reset ? items : tlItems.concat(items);
    const tail = tlItems.length ? (Number(tlItems[tlItems.length - 1].seq) || 0) : 0;
    const hasTs = typeof data.next_before_ts === 'string' && data.next_before_ts !== '';
    const hasSeq = Number(data.next_before_seq) > 0;
    if (hasTs || hasSeq) {
      // 新后端：游标取响应的 next_before_ts / next_before_seq（条目本身不再参与推算）
      tlCursorTs = hasTs ? data.next_before_ts : '';
      tlCursorSeq = hasSeq ? Number(data.next_before_seq) : 0;
      tlMore = !!data.more && (hasTs || hasSeq);
    } else {
      // 旧后端/mock 未给游标字段：退回从最后一条自己推 seq（末条 seq<=0 视为到底）
      tlCursorTs = '';
      tlCursorSeq = 0;
      tlMore = !!data.more && tail > 0;
    }
    renderTimeline();
  }

  // —— 各项目待办聚合（沿用现有渲染，点行跳转对应项目） ——
  async function loadPending() {
    const r = await ZB.api.get('/api/ledger/pending')
      .catch(e => ({ ok: false, code: 0, data: { error: String(e) } }));
    if (!r.ok) {
      pendingCount = null;
      pendingEl.innerHTML = '<div class="lg-error">' + ZB.esc('各项目待办读取失败：' + ((r.data && r.data.error) || ('HTTP ' + r.code))) + '</div>';
      renderTabCounts();
      return;
    }
    const items = (r.data && r.data.pending) || [];
    pendingCount = items.length;
    renderTabCounts();
    if (!items.length) {
      pendingEl.innerHTML = '<div class="empty">' + emptySVG('doc') +
        '<p>无未决项<br>各项目需求/缺陷均已闭环</p></div>';
      return;
    }
    pendingEl.innerHTML = '<div class="tablewrap"><table class="lgtable lgpend"><tbody>' + items.map(it => {
      const sev = it.kind === 'bug' ? '<span class="pill ' + (it.severity === 'P0' || it.severity === 'P1' ? 'red' : 'orange') + '">' + ZB.esc(it.severity || '') + '</span>' : '';
      return '<tr class="lg-pendrow" data-id="' + ZB.esc(it.project_id) + '" title="' + ZB.esc(it.project_root) + '">' +
        '<td class="wp-sev">' + sev + '</td>' +
        '<td class="mono wp-id">' + ZB.esc(it.id) + '</td>' +
        '<td title="' + ZB.esc(it.title) + '"><span class="lg-ell">' + ZB.esc(it.title) + '</span></td></tr>';
    }).join('') + '</tbody></table></div>';
  }

  // —— 复制编号：clipboard API 优先，execCommand 兜底；按钮文案可见反馈（无原生弹窗） ——
  function copyText(btn, text) {
    const restore = good => {
      if (!btn.isConnected) return;
      btn.textContent = good ? '已复制' : '复制失败';
      setTimeout(() => { if (btn.isConnected) btn.textContent = '复制编号'; }, COPY_FEEDBACK_MS);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(() => restore(true), () => restore(false));
      return;
    }
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed'; ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    let good = false;
    try { good = document.execCommand('copy'); } catch (e) { good = false; }
    document.body.removeChild(ta);
    restore(good);
  }

  function renderEmptyAll() {
    projEl.textContent = '项目';
    projSubEl.textContent = '';
    roundBarEl.innerHTML = '';
    gateEl.innerHTML = '';
    detailEl.hidden = true;
    if (modalEl) modalEl.hidden = true;
    mainTableEl.innerHTML = '<div class="empty">' + emptySVG('doc') +
      '<p>还没有台账数据<br>zb ledger add-req / add-bug 或 migrate 建库后此页自动填充</p></div>';
    tlFilterEl.innerHTML = '';
    tlItems = [];
    tlMore = false;
    tlCursorTs = '';
    tlCursorSeq = 0;
    renderTimeline();
    testFilter = 'all';
    renderTestList();
    renderTabCounts();
  }

  async function loadProject(id, reqToSelect) {
    const sameProject = id === currentId;
    const keepOnlyFull = sameProject ? onlyFull : false;
    const keepTlKinds = sameProject ? tlKinds.slice() : [];
    currentId = id;
    trace = null;
    selectedReq = reqToSelect || null;
    detail = null;
    roundBack = 0;
    roundPaged = false;
    openerEl = null;
    if (modalEl) modalEl.hidden = true;
    onlyFull = keepOnlyFull;
    matrixCols = MATRIX_COLS;
    cellSel = null;
    tlKinds = keepTlKinds;
    tlItems = [];
    tlMore = false;
    tlCursorTs = '';
    tlCursorSeq = 0;
    tlErrShown = false;
    tlExpanded.clear();
    tlSeq++;
    testFilter = 'all';
    writeHash();
    renderChips();
    const p = projects.find(x => x.id === id) || {};
    projEl.textContent = shortRoot(p.root) || id;
    projSubEl.textContent = p.root || '';
    renderMain();
    renderDetail();
    renderTimelineFilter();
    renderTimeline();
    renderTestList();
    loadCheckpoint(id);

    const r = await ZB.api.get('/api/ledger/projects/' + enc(id) + '/trace')
      .catch(e => ({ ok: false, code: 0, data: { error: String(e) } }));
    if (currentId !== id) return; // 已切走：丢弃过期响应
    if (!r.ok) {
      const msg = (r.data && r.data.error) || p.error || ('HTTP ' + r.code);
      setError('台账读取失败：' + msg);
      trace = { error: msg, reqs: [], bugs: [], runs: [], results: [], tests: [], kinds: [], counts: {} };
    } else {
      trace = r.data || { error: '空响应', reqs: [], bugs: [], runs: [], results: [], tests: [], kinds: [], counts: {} };
      const terr = trace.error || p.error || '';
      if (terr) {
        trace.error = terr;
        setError('台账读取失败：' + terr);
      } else {
        setError('');
      }
    }
    renderStats();
    renderMain();
    renderTabCounts();
    renderTimelineFilter();
    renderTestList();
    // 深链 req 不存在于本项目时清掉选中态，避免详情请求无效编号
    if (selectedReq && !itemsList().some(x => x.id === selectedReq)) {
      selectedReq = null;
      detail = null;
      writeHash();
    }
    renderDetail();
    if (selectedReq) { openDetail(); loadDetail(); }
    loadTimeline(true);
  }

  async function loadAll() {
    const h = readHash();
    // 网址里带的筛选条件优先（刷新/分享链接后还原），并同步到搜索框
    fState = { q: h.q, st: h.st, tt: h.tt, ty: h.ty };
    if (qEl) qEl.value = fState.q;
    setError('');
    const r = await ZB.api.get('/api/ledger/projects')
      .catch(e => ({ ok: false, code: 0, data: { error: String(e) } }));
    if (!r.ok) apiFail('读取项目列表失败', r);
    projects = (r.ok && r.data && r.data.projects) || [];
    renderChips();
    const eligible = eligibleProjects();
    if (!eligible.length) {
      currentId = null;
      trace = null;
      selectedReq = null;
      detail = null;
      if (modalEl) modalEl.hidden = true;
      setTab(h.tab || storedTab() || 'items', false);
      renderStats();
      renderEmptyAll();
      writeHash();
      return;
    }
    let target = '';
    if (h.proj && eligible.some(p => p.id === h.proj)) target = h.proj;
    else if (currentId && eligible.some(p => p.id === currentId)) target = currentId;
    else target = eligible[0].id;
    const req = (h.req && (!h.proj || target === h.proj)) ? h.req : '';
    // 读回 hash 时 tab 优先于 localStorage；带 req 的深链强制切到「功能清单」
    // 并打开该功能点弹窗（loadProject 内主表渲染完后执行）
    setTab(req ? 'items' : (h.tab || storedTab() || 'items'), false);
    await loadProject(target, req);
  }

  chipsEl.addEventListener('click', ev => {
    const chip = ev.target.closest('.lg-chip[data-id]');
    if (chip) loadProject(chip.getAttribute('data-id'), '');
  });
  refreshEl.addEventListener('click', () => {
    loadPending();
    loadAll();
  });
  roundBarEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-act]');
    if (!btn || btn.disabled) return;
    const act = btn.getAttribute('data-act');
    if (act === 'older') { roundBack++; roundPaged = true; }
    else if (act === 'newer') { roundBack = Math.max(0, roundBack - 1); roundPaged = true; }
    else if (act === 'onlyfull') { onlyFull = !onlyFull; roundBack = 0; roundPaged = false; }
    renderMain();
  });
  mainTableEl.addEventListener('click', ev => {
    if (ev.target.closest('[data-lgclear]')) { clearFilters(); return; }
    const tr = ev.target.closest('tr.lg-mainrow[data-req]');
    if (tr) selectReq(tr.getAttribute('data-req'), tr);
  });
  detailHeadEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-copy]');
    if (btn) { copyText(btn, btn.getAttribute('data-copy') || ''); return; }
    if (ev.target.closest('[data-lgclose]')) closeDetail();
  });
  if (modalEl) {
    modalEl.addEventListener('click', ev => {
      if (ev.target.closest('[data-lgclose]')) closeDetail();
    });
  }
  document.addEventListener('keydown', ev => {
    if (ev.key === 'Escape' && modalEl && !modalEl.hidden) {
      ev.preventDefault();
      closeDetail();
    }
  });
  if (tabsEl) {
    tabsEl.addEventListener('click', ev => {
      const btn = ev.target.closest('button[data-lgtab]');
      if (!btn) return;
      setTab(btn.getAttribute('data-lgtab') || 'items', true);
    });
  }
  // resize 重算轮次窗口：用户手动翻过页就不打扰；主表隐藏时等切回页签再算
  lgResizeHook = function () {
    if (activeTab !== 'items' || !currentId || !trace || roundPaged) return;
    renderMain();
  };
  matrixEl.addEventListener('click', ev => {
    const cell = ev.target.closest('td[data-mt]');
    if (cell) {
      const raw = cell.getAttribute('data-mt') || '';
      const i = raw.indexOf('|');
      if (i > 0) {
        cellSel = { testId: raw.slice(0, i), roundId: raw.slice(i + 1) };
        if (detail && !detail.error) renderMatrix(detail.tests || [], detail.rounds || []);
      }
      return;
    }
    const actBtn = ev.target.closest('button[data-mact]');
    if (actBtn && detail && !detail.error) {
      const act = actBtn.getAttribute('data-mact');
      if (act === 'more') matrixCols += MATRIX_STEP;
      else if (act === 'collapse') matrixCols = MATRIX_COLS;
      renderMatrix(detail.tests || [], detail.rounds || []);
    }
  });
  tlFilterEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-tlkind]');
    if (!btn) return;
    const k = btn.getAttribute('data-tlkind') || '';
    tlKinds = k ? [k] : [];
    renderTimelineFilter();
    loadTimeline(true);
  });
  tlMoreEl.addEventListener('click', ev => {
    if (!ev.target.closest('button[data-tlmore]') || tlLoading) return;
    loadTimeline(false);
  });
  tlListEl.addEventListener('click', ev => {
    const exp = ev.target.closest('button[data-tl-expand]');
    if (exp) {
      tlExpanded.add(exp.getAttribute('data-tl-expand') || '');
      renderTimeline();
      return;
    }
    const btn = ev.target.closest('button[data-tl-req]');
    if (btn) selectReq(btn.getAttribute('data-tl-req'), btn);
  });
  testsFilterEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-testfilter]');
    if (!btn) return;
    testFilter = btn.getAttribute('data-testfilter') || 'all';
    renderTestList();
  });
  // 筛选条：胶囊单选 / 清除 / 搜索（输入即筛；搜索框不重建，焦点不丢）
  if (filterEl) {
    filterEl.addEventListener('click', ev => {
      if (ev.target.closest('[data-lgclear]')) { clearFilters(); return; }
      const btn = ev.target.closest('button[data-lgst],button[data-lgtt],button[data-lgty]');
      if (!btn) return;
      const pick = (attr, valid) => {
        const v = btn.getAttribute(attr);
        return (v === 'all' || valid.indexOf(v) >= 0) ? v : null;
      };
      const st = pick('data-lgst', FS_ST), tt = pick('data-lgtt', FS_TT), ty = pick('data-lgty', FS_TY);
      if (st) fState.st = st;
      if (tt) fState.tt = tt;
      if (ty) fState.ty = ty;
      applyFilter();
    });
    if (qEl) {
      qEl.addEventListener('input', () => {
        fState.q = qEl.value.trim().slice(0, 80);
        applyFilter();
      });
      qEl.addEventListener('keydown', ev => {
        // 搜索框里按 Esc 只清空搜索（不冒泡到弹窗的 Esc 关闭）
        if (ev.key === 'Escape' && qEl.value) {
          ev.stopPropagation();
          qEl.value = '';
          fState.q = '';
          applyFilter();
        }
      });
    }
  }
  testListEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-tl-req]');
    if (btn) selectReq(btn.getAttribute('data-tl-req'), btn);
  });
  pendingEl.addEventListener('click', ev => {
    const tr = ev.target.closest('.lg-pendrow');
    if (!tr) return;
    const id = tr.getAttribute('data-id');
    if (id && eligibleProjects().some(p => p.id === id)) loadProject(id, '');
  });

  loadPending();
  loadAll();
};


// ------------------------- statusbar（状态条页·安装态与只读预览） -------------------------
// 2026-11-29 M4：样式五组/侧栏打开方式/模型上下文上限表单已迁 settings.js
// （/settings#statusbar）。本页保留安装状态卡（5s 轮询 + CLI 命令复制）与
// 实时预览（按已保存配置只读渲染 inline style；样式保存后 ≤10s 状态条自动
// 拉取，本页刷新即见）。安装/卸载刻意无端点（计划致命项 #2：自动路径绝不
// 静默弹 UAC）——页面只展示 CLI 命令+复制按钮。
// 契约 mock=?mock=1（mock.js：state=injected/writable=false 典型样例）。
pages.statusbar = function () {
  const stateEl = document.getElementById('sb-state');
  const previewEl = document.getElementById('sb-preview');
  if (!stateEl || !previewEl) return;

  // 预览归一与后端 defaultStatusbarConfig 同值（只读展示，保存逻辑已迁）。
  const DEFAULTS = { color: '', font_family: "Consolas, 'Cascadia Code', monospace",
    font_size: 16, gap: 10, letter_spacing: 1 };
  function intIn(v, def, lo, hi) {
    const n = Number(v);
    return Number.isInteger(n) && n >= lo && n <= hi ? n : def;
  }
  function normalizeCfg(c) {
    c = c || {};
    return {
      color: typeof c.color === 'string' ? c.color : DEFAULTS.color,
      font_family: typeof c.font_family === 'string' ? c.font_family : DEFAULTS.font_family,
      font_size: intIn(c.font_size, DEFAULTS.font_size, 8, 20),
      gap: intIn(c.gap, DEFAULTS.gap, 0, 40),
      letter_spacing: intIn(c.letter_spacing, DEFAULTS.letter_spacing, -2, 10)
    };
  }
  function applyPreview(c) {
    // 预览条底座在 statusbar.html <style>（扁平无底色，color 落 CSS 类的
    // var(--ink-2)），五个可调键在此同步直写 inline style 覆盖（与注入侧
    // statusbar.js applyConfig 同键同语义——columnGap 承载「间隔」；
    // color 空串=自动，写空即回退类值随主题）。
    const cfg = normalizeCfg(c);
    previewEl.style.color = cfg.color || '';
    previewEl.style.fontFamily = cfg.font_family || '';
    previewEl.style.fontSize = cfg.font_size + 'px';
    previewEl.style.columnGap = cfg.gap + 'px';
    previewEl.style.letterSpacing = cfg.letter_spacing + 'px';
  }
  function loadPreview() {
    ZB.api.get('/api/statusbar/config').then(r => {
      if (r.ok && r.data && r.data.config) applyPreview(r.data.config);
    }).catch(() => { /* 预览属增强：失败保留缺省样式，不阻断安装态卡 */ });
  }

  // —— 复制：clipboard API 优先（127.0.0.1 属安全上下文），execCommand 兜底；
  //    按钮文案短暂反馈后复原（全站无 toast 机制，同 notice 通道精神）。 ——
  function copyText(btn, text) {
    const restore = good => {
      btn.textContent = good ? '已复制' : '复制失败';
      setTimeout(() => { btn.textContent = '复制'; }, 1500);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(() => restore(true), () => restore(false));
      return;
    }
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed'; ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    let good = false;
    try { good = document.execCommand('copy'); } catch (e) { good = false; }
    document.body.removeChild(ta);
    restore(good);
  }

  // —— 安装状态卡：四态徽标（injected 青/clean 中性/其余琥珀警示）+asar 路径
  //    ellipsis+端口+备份三态+CLI 命令复制行。 ——
  const SB_STATE = {
    injected: ['已注入', 'cyan'],
    clean: ['未注入', 'gray'],
    needs_reinstall: ['需重装（升级覆盖或端口漂移）', 'orange'],
    inaccessible: ['无法读取 asar', 'orange']
  };
  function backupPill(st) {
    if (!st.backup_exists) return '<span class="pill gray">备份缺失</span>';
    return st.backup_size_match
      ? '<span class="pill green">备份完好</span>'
      : '<span class="pill orange">备份大小不符</span>';
  }
  function renderState(st) {
    if (!st) return; // 首帧骨架保留（loadState 失败静默，下轮重试）
    const badge = SB_STATE[st.state] || [st.state, 'gray'];
    const cmds = [
      ['install', '安装（需管理员权限，UAC 提权）'],
      ['remove', '卸载（需管理员权限，优先备份还原）'],
      ['check', '状态检查（终端只读）']
    ];
    stateEl.innerHTML =
      '<div class="sb-kv"><span class="k">当前状态</span><span class="v">' +
        '<span class="pill ' + badge[1] + '">' + ZB.esc(badge[0]) + '</span></span></div>' +
      '<div class="sb-kv"><span class="k">asar 路径</span><span class="v mono" title="' +
        ZB.esc(st.asar || '') + '"><span class="sb-ell">' + ZB.esc(st.asar || '—') + '</span></span></div>' +
      '<div class="sb-kv"><span class="k">数据端口</span><span class="v mono">' +
        ZB.esc(st.port == null ? '—' : String(st.port)) + '</span></div>' +
      '<div class="sb-kv"><span class="k">写入权限</span><span class="v">' +
        (st.writable ? '<span class="pill green">可写</span>'
          : '<span class="pill orange">不可写</span> <span class="sub" style="margin:0">需要管理员权限，请在终端执行下方命令</span>') +
      '</span></div>' +
      '<div class="sb-kv"><span class="k">注入备份</span><span class="v">' + backupPill(st) + '</span></div>' +
      '<div class="sb-cmds">' + cmds.map(c =>
        '<div class="sb-cmd"><span class="mono">zb statusbar ' + c[0] + '</span>' +
        '<button type="button" class="btn sm" data-sbcopy="zb statusbar ' + c[0] +
        '" title="' + ZB.esc(c[1]) + '">复制</button></div>').join('') +
      '</div>';
  }

  let stateBusy = false;
  async function loadState() {
    if (stateBusy) return; // 上一轮未归并：跳过本轮，防请求堆积
    stateBusy = true;
    try {
      const r = await ZB.api.get('/api/statusbar/state');
      if (r.ok && r.data && r.data.ok) renderState(r.data);
    } finally { stateBusy = false; }
  }

  // —— 样式表单绑定/保存/恢复默认已迁 settings.js（/settings#statusbar）；
  //    本页只保留安装态卡与预览（loadPreview）。
  stateEl.addEventListener('click', ev => {
    const btn = ev.target.closest('button[data-sbcopy]');
    if (btn) copyText(btn, btn.getAttribute('data-sbcopy'));
  });

  loadState();
  loadPreview();
  setInterval(loadState, 5000); // 5s 轮询刷新安装态徽标（全页跳转即随页销毁）
};

// ============================================================
// 8. 入口（app.js defer → DOM 已就绪；topbar 注入后按 data-page 启动控制器）
// ============================================================
ZB.pages = pages;
ZB.mockOn = MOCK;
const page = document.body.dataset.page || '';
ZB.mountTopbar(page);
ZB.mountBackTop();
ZB.refreshPalette(); // T1b：任何 option 构建前初始化色板（head 防闪脚本已定 data-theme）
if (pages[page]) pages[page]();
// settings 页逻辑在 settings.js（settings.html 中先于本文件 defer 加载：
// 顶层只挂 window.initSettingsPage，调用期 ZB 数据层已就位）。
if (page === 'settings' && typeof window.initSettingsPage === 'function') window.initSettingsPage();
})();
