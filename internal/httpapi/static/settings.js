// settings.js — /settings 单页设置中心（2026-11-29 M3/M4，计划
// task/2026-11-29-zb设置页统一与子代理配置.md）。
// 加载契约：settings.html 中本文件先于 app.js 以 defer 加载；顶层只注册
// window.initSettingsPage（不触碰 ZB），由 app.js 入口按 data-page=settings
// 调用（调用期 app.js IIFE 已执行，ZB/页面拓扑均就位）。
// 迁移来源：原 topbar 齿轮「定时任务设置」浮窗（app.js 内 scheduleHTML/
// bindSchedule/loadScheduleInto/loadSearchKeysInto/ZB.openSettings，已删除）。
// 红线（计划领域致命项 4/5）：动态内容一律 ZB.esc；终值同步直写禁 rAF；
// 禁原生确认/提示对话框（IAB 宿主挂起）——清除类操作走 ZB.arm 两段式确认；
// 子代理并发文案不得夸大（只限同轮并行调用数；总是后台关闭后的在飞约束
// 为代码路径推定，未真机验证）。
(function () {
'use strict';

function $id(id) { return document.getElementById(id); }

function errHTML(what, e) {
  return '<div class="muted">' + what + '加载失败: ' + ZB.esc(String((e && e.message) || e)) + '</div>';
}

// ============================================================
// 0. 分区左导航（2026-11-29）：hash 定位 + 只显当前分区
// ============================================================
// 契约：七区 id 与 settings.html 的 nav[data-sec] 同名；点击只切显隐（不滚动、
// 不整页重载），URL 用 replaceState 同步（不产生历史条目、不触发 hashchange）；
// 进入页面按 hash 定位——statusbar.html / review.html 的
// /settings#statusbar、/settings#guard 跳转依赖本函数。各区控件 id 与绑定
// 逻辑不变（本函数只动 section[hidden] 与 nav 按钮态）。
const SET_SECTIONS = ['schedule', 'agent', 'search', 'statusbar', 'guard', 'ui', 'subagent'];

function showSettingsSection(key, syncHash) {
  if (SET_SECTIONS.indexOf(key) < 0) key = SET_SECTIONS[0]; // 未知/空 hash → 默认定时任务
  SET_SECTIONS.forEach(k => {
    const sec = $id(k);
    if (sec) sec.hidden = (k !== key);
  });
  const nav = $id('set-nav');
  if (nav) {
    nav.querySelectorAll('.set-nav-btn').forEach(btn => {
      const on = btn.getAttribute('data-sec') === key;
      btn.classList.toggle('active', on);
      if (on) btn.setAttribute('aria-current', 'true');
      else btn.removeAttribute('aria-current');
    });
  }
  if (syncHash) {
    try { history.replaceState(null, '', '#' + key); } catch (e) { /* 非 http 场景静默 */ }
  }
}

function initSettingsNav() {
  const nav = $id('set-nav');
  if (nav) {
    nav.addEventListener('click', ev => {
      const btn = ev.target.closest ? ev.target.closest('.set-nav-btn') : null;
      if (!btn) return;
      showSettingsSection(btn.getAttribute('data-sec'), true);
    });
  }
  // 外部链接/手动改 hash（含浏览器前进后退）同样定位；replaceState 不触发本事件。
  window.addEventListener('hashchange', () => {
    showSettingsSection(location.hash.replace(/^#/, ''), false);
  });
  // 首轮：有 hash 按 hash（保持）；无 hash 落默认区并补上 #schedule。
  showSettingsSection(location.hash.replace(/^#/, ''), !location.hash);
}

// ============================================================
// 1. 定时任务（自 app.js 浮窗迁入）：tasks 按行收集提交
// ============================================================
// 渲染/绑定纪律（原浮窗注释保留）：本页每次 renderX 重建容器 innerHTML，
// 事件绑定必须随每次渲染重挂，禁一次性全局 bind。
let opsState = null; // GET /api/ops/schedule 最近一次回显（schedule/agent 两区共用）

function scheduleTasks(s) {
  if (s.tasks && s.tasks.length) return s.tasks;
  return [{ name: 'integrate', enabled: !!s.enabled, time: s.time || '' }];
}

function taskMeta(name) {
  return (ZB.OPS_TASKS && ZB.OPS_TASKS[name]) || { label: name, desc: '' };
}

function renderSchedule(notice) {
  const box = $id('schedule-body');
  const s = opsState || {};
  const taskRows = scheduleTasks(s).map(t => {
    const meta = taskMeta(t.name);
    return '<div class="setrow"><label class="switch" title="启用' + ZB.esc(meta.label) + '">' +
      '<input type="checkbox" data-schtask="' + ZB.esc(t.name) + '" data-field="enabled"' + (t.enabled ? ' checked' : '') + '><span class="track"></span></label>' +
      '<span><b>' + ZB.esc(meta.label) + '</b> <span class="sid">' + ZB.esc(t.name) + '</span></span>' +
      '<input type="time" data-schtask="' + ZB.esc(t.name) + '" data-field="time" value="' + ZB.esc(t.time || '') + '">' +
      '<button class="btn ghost" type="button" data-run="' + ZB.esc(t.name) + '">立即运行</button>' +
      '<span class="hint">' + ZB.esc(meta.desc) + '</span></div>';
  }).join('');
  box.innerHTML = '<div class="setgroup"><div class="setgroup-title">整理与调优</div>' +
    '<div class="hint">双任务时刻建议错开（同时刻触发时互斥，后到者记 conflict）</div>' + taskRows + '</div>' +
    '<div class="setrow" style="margin-top:2px"><span class="hint">整理/调优任务无需密钥照常运行；仅「采纳建议自动实现(impl)」需要密钥，未配置时源码类建议保持受阻不空跑</span></div>' +
    '<div class="setrow"><button class="btn" id="sch-tasks-save" type="button">保存调度</button>' +
    '<span class="hint">上次运行：<b class="num">' + ZB.esc(s.last_run || '—') + '</b> · 状态 <span class="pill ' +
    ((s.last_status === 'ok' || s.last_status === 'success') ? 'green' : (s.last_status === 'running' ? 'cyan' : 'orange')) + '">' + ZB.esc(ZB.zh.status(s.last_status || '—')) + '</span></span></div>' +
    '<div class="status" id="sch-status" style="margin:6px 0 0"></div>';
  bindSchedule(box);
  if (notice) $id('sch-status').textContent = notice;
}

function bindSchedule(box) {
  const st = $id('sch-status');
  // 保存只提交 tasks（后端部分更新语义：缺省字段保持旧值，agent 区字段
  // 由本页 #agent 的独立保存按钮负责，互不覆盖未保存编辑）。
  box.querySelector('#sch-tasks-save').addEventListener('click', () => {
    const rows = {};
    box.querySelectorAll('[data-schtask]').forEach(el => {
      const n = el.getAttribute('data-schtask');
      (rows[n] = rows[n] || {})[el.getAttribute('data-field')] = el;
    });
    const tasks = Object.keys(rows).map(n => ({
      name: n,
      enabled: !!(rows[n].enabled && rows[n].enabled.checked),
      time: (rows[n].time && rows[n].time.value) || ''
    }));
    st.textContent = '保存中…';
    ZB.api.post('/api/ops/schedule', { tasks: tasks }).then(r => {
      if (!r.ok) { st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误'); return; }
      refreshOps().then(() => renderSchedule('已保存（调度器每分钟重读）'))
        .catch(e => { st.textContent = '已保存但回显失败: ' + e; });
    }).catch(e => { st.textContent = '请求失败: ' + e; });
  });
  // 每行「立即运行」：POST /api/ops/run 显式带 task（与行绑定一致）。
  box.querySelectorAll('button[data-run]').forEach(btn => {
    btn.addEventListener('click', () => {
      const task = btn.getAttribute('data-run');
      const label = taskMeta(task).label;
      st.textContent = '触发' + label + '中…';
      ZB.api.post('/api/ops/run', { task: task }).then(r => {
        st.textContent = r.ok ? '已触发' + label + '（报告稍后出现在列表）' :
          '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误');
      }).catch(e => { st.textContent = '请求失败: ' + e; });
    });
  });
}

// ============================================================
// 2. Agent 与密钥（自浮窗迁入）：impl 直连配置，独立保存
// ============================================================
function renderAgent(notice) {
  const box = $id('agent-body');
  const s = opsState || {};
  box.innerHTML =
    '<div class="setgroup"><div class="setgroup-title">impl 密钥</div>' +
    '<div class="setrow"><label>API 密钥（仅建议实现 impl 用，永不回显）：</label>' +
    '<input type="password" id="sch-apikey" placeholder="' + (s.api_key_set ? '已配置（输入即覆盖）' : 'ZCODE_API_KEY') + '" style="width:280px">' +
    '<button class="btn ghost" id="sch-setkey" type="button">保存密钥</button>' +
    (s.api_key_set ? '<span class="pill green">密钥已配置</span>' : '<span class="pill orange">未配置（impl 受阻）</span>') + '</div></div>' +
    '<div class="setgroup"><div class="setgroup-title">模型与网关</div>' +
    '<div class="setrow"><label>模型：</label>' +
    '<input type="text" id="sch-model" value="' + ZB.esc(s.model || '') + '" style="width:190px">' +
    '<label>网关：</label>' +
    '<input type="text" id="sch-baseurl" value="' + ZB.esc(s.base_url || '') + '" style="width:250px">' +
    '<span class="hint">仅建议实现(impl)直连使用，留空恢复缺省</span></div>' +
    '<div class="setrow"><label>最大轮次：</label>' +
    '<input type="number" id="sch-maxturns" min="0" value="' + ZB.esc(String(s.max_turns || 40)) + '" style="width:76px">' +
    '<label>token 预算：</label>' +
    '<input type="number" id="sch-budget" min="0" value="' + ZB.esc(String(s.budget_tokens || 500000)) + '" style="width:100px">' +
    '<span class="hint">impl agent 双硬顶（轮数/token 累计输入+输出），0 恢复缺省</span></div>' +
    '<div class="setrow"><label>禁用工具：</label>' +
    '<input type="text" id="sch-disallowed" value="' + ZB.esc((s.disallowed_tools || []).join(',')) + '" style="width:210px">' +
    '<span class="hint">兼容保留字段（Go agent 工具集固定），清空恢复缺省</span></div>' +
    '<div class="setrow"><label>zb 源码目录：</label>' +
    '<input type="text" id="sch-repodir" value="' + ZB.esc(s.repo_dir || '') + '" style="width:270px">' +
    '<span class="hint">留空自动探测（ZB_REPO_DIR / D:..Z: 盘扫），探测不到时代理跳过源码修改</span></div>' +
    '<div class="setrow"><button class="btn" id="sch-save" type="button">保存设置</button>' +
    '<span class="hint">只写 agent 区字段，不动调度</span></div></div>' +
    '<div class="status" id="sch-status-agent" style="margin:6px 0 0"></div>';
  bindAgent(box);
  if (notice) $id('sch-status-agent').textContent = notice;
}

function bindAgent(box) {
  const st = $id('sch-status-agent');
  box.querySelector('#sch-save').addEventListener('click', () => {
    st.textContent = '保存中…';
    ZB.api.post('/api/ops/schedule', {
      model: box.querySelector('#sch-model').value.trim(),
      base_url: box.querySelector('#sch-baseurl').value.trim(),
      max_turns: parseInt(box.querySelector('#sch-maxturns').value, 10) || 0,
      budget_tokens: parseInt(box.querySelector('#sch-budget').value, 10) || 0,
      disallowed_tools: box.querySelector('#sch-disallowed').value.split(',').map(x => x.trim()).filter(Boolean),
      repo_dir: box.querySelector('#sch-repodir').value.trim()
    }).then(r => {
      if (!r.ok) { st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误'); return; }
      refreshOps().then(() => renderAgent('已保存')).catch(e => { st.textContent = '已保存但回显失败: ' + e; });
    }).catch(e => { st.textContent = '请求失败: ' + e; });
  });
  box.querySelector('#sch-setkey').addEventListener('click', () => {
    const key = box.querySelector('#sch-apikey').value.trim();
    if (!key) { st.textContent = '请先输入密钥'; return; }
    st.textContent = '保存密钥…';
    ZB.api.post('/api/ops/apikey', { api_key: key }).then(r => {
      if (!r.ok) { st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误'); return; }
      refreshOps().then(() => renderAgent('密钥已保存（不回显）'))
        .catch(e => { st.textContent = '密钥已保存但回显失败: ' + e; });
    }).catch(e => { st.textContent = '请求失败: ' + e; });
  });
}

function refreshOps() {
  return ZB.api.get('/api/ops/schedule').then(r => {
    if (!r.ok) throw new Error((r.data && r.data.error) || ('HTTP ' + r.code));
    opsState = r.data;
    return r.data;
  });
}

function loadScheduleAndAgent() {
  refreshOps().then(() => {
    renderSchedule('');
    renderAgent('');
  }).catch(e => {
    $id('schedule-body').innerHTML = errHTML('定时任务', e);
    $id('agent-body').innerHTML = errHTML('Agent 设置', e);
  });
}

// ============================================================
// 3. 搜索 Key（自浮窗迁入）：只提交填写项，清除走两段式确认
// ============================================================
function renderSearch() {
  const box = $id('search-body');
  box.innerHTML =
    '<div class="setrow"><label>Exa API Key：</label>' +
    '<input type="password" id="sk-exa" placeholder="状态加载中…" style="width:280px">' +
    '<button class="btn ghost" id="sk-clear-exa" type="button">清除</button></div>' +
    '<div class="setrow"><label>Tavily API Key：</label>' +
    '<input type="password" id="sk-tavily" placeholder="状态加载中…" style="width:280px">' +
    '<button class="btn ghost" id="sk-clear-tavily" type="button">清除</button></div>' +
    '<div class="setrow"><button class="btn ghost" id="sk-save" type="button">保存</button>' +
    '<span class="hint">只提交填写的项；「清除」按钮单独移除对应 key；Exa 变更需重启 ZCode 生效</span></div>' +
    '<div class="status" id="sk-status" style="margin:6px 0 0"></div>';
  bindSearch(box);
  loadSearchKeysInto(box);
}

function bindSearch(box) {
  // 只提交 trim 后非空字段——空框=该项不动（防只填一项时另一项被空串清除）。
  box.querySelector('#sk-save').addEventListener('click', () => {
    const st = $id('sk-status');
    const exa = box.querySelector('#sk-exa').value.trim();
    const tv = box.querySelector('#sk-tavily').value.trim();
    if (!exa && !tv) { st.textContent = '两框均为空，无变更（移除单项请点该行的「清除」）'; return; }
    const payload = {};
    if (exa) payload.exa_key = exa;
    if (tv) payload.tavily_key = tv;
    st.textContent = '保存中…';
    ZB.api.post('/api/ops/searchkeys', payload).then(r => {
      if (!r.ok || (r.data && r.data.ok === false)) {
        st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误');
        loadSearchKeysInto(box); // 部分失败：已完成项仍刷新指纹回显
        return;
      }
      st.textContent = (r.data && r.data.restart_required) ?
        '已保存，Exa 变更重启 ZCode 后生效' : '已保存';
      box.querySelector('#sk-exa').value = '';
      box.querySelector('#sk-tavily').value = '';
      loadSearchKeysInto(box);
    }).catch(e => { st.textContent = '请求失败: ' + e; });
  });
  // 行内「清除」：单独提交该项空串（契约：字段缺省=不动、空串=清除）；
  // 两段式确认（ZB.arm）防误触，成功后清输入框并刷新指纹回显。
  const bindClearKey = (btnId, inputId, field) => {
    const kbtn = box.querySelector(btnId);
    kbtn.addEventListener('click', () => {
      if (!ZB.arm(kbtn, '确认清除？')) return;
      const st = $id('sk-status');
      st.textContent = '清除中…';
      ZB.api.post('/api/ops/searchkeys', { [field]: '' }).then(r => {
        if (!r.ok || (r.data && r.data.ok === false)) {
          st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误');
          return;
        }
        st.textContent = '已清除';
        box.querySelector(inputId).value = '';
        loadSearchKeysInto(box);
      }).catch(e => { st.textContent = '请求失败: ' + e; });
    });
  };
  bindClearKey('#sk-clear-exa', '#sk-exa', 'exa_key');
  bindClearKey('#sk-clear-tavily', '#sk-tavily', 'tavily_key');
}

// 搜索 Key 状态回显：GET /api/ops/searchkeys 只回指纹（前 4+…+后 4，
// 未配置=null），写入两框 placeholder；回显属增强，失败降级不阻断保存。
function loadSearchKeysInto(box) {
  ZB.api.get('/api/ops/searchkeys').then(r => {
    const d = (r.ok && r.data) || null;
    const ph = v => (v && v.configured && v.fingerprint) ? '当前指纹 ' + v.fingerprint :
      (d ? '未配置' : '状态获取失败(' + r.code + ')');
    const exaEl = box.querySelector('#sk-exa');
    const tvEl = box.querySelector('#sk-tavily');
    if (!exaEl || !tvEl) return;
    exaEl.placeholder = ph(d && d.exa);
    tvEl.placeholder = ph(d && d.tavily);
  }).catch(() => {
    const exaEl = box.querySelector('#sk-exa');
    const tvEl = box.querySelector('#sk-tavily');
    if (exaEl) exaEl.placeholder = '状态获取失败';
    if (tvEl) tvEl.placeholder = '状态获取失败';
  });
}

// ============================================================
// 4. 状态条与上下文（自 /statusbar 设置页迁入，2026-11-29 M4）：样式五组 +
//    侧栏打开方式 + 模型上下文上限。字段 id/请求体形状与原页逐字一致（零改动
//    迁移）；保存即落盘，状态条与 ZCode provider 配置均 ≤10s 自动拉取生效
//    （即时生效，无需重启 ZCode）。
// ============================================================
// 校验规则与后端 statusbarPatchConfig 逐条镜像（范围/格式单处漂移=400 报错
// 直接暴露给用户，故前端同规则前置拦截）；DEFAULTS 与 defaultStatusbarConfig
// 同值（新增键两处同步改）。
function initStatusbarSettings() {
  const box = $id('statusbar-body');
  if (!box) return;
  const saveBtn = $id('sb-save');
  const resetBtn = $id('sb-reset');
  const noticeEl = $id('sb-notice');
  const colorEl = $id('sb-color');
  const colorTextEl = $id('sb-colortext');
  const autoEl = $id('sb-autocolor');
  const fontSelEl = $id('sb-fontsel');
  const fontCustomEl = $id('sb-fontcustom');
  const fsEl = $id('sb-fs');
  const gapEl = $id('sb-gap');
  const lsEl = $id('sb-ls');
  const sideOpenEl = $id('sb-sideopen');
  const fsV = $id('sb-fsv');
  const gapV = $id('sb-gapv');
  const lsV = $id('sb-lsv');

  const HEX_RE = /^#[0-9a-fA-F]{3,8}$/;
  const RGB_RE = /^rgba?\([^)]*\)$/;
  // color 空串=自动跟随界面（继承宿主文字色，亮暗自适应；2026-11-25 v2 流内
  // 挂载版默认）。DEFAULTS 与 defaultStatusbarConfig 同值（新增键两处同步改）。
  const DEFAULTS = { color: '', font_family: "Consolas, 'Cascadia Code', monospace",
    font_size: 16, gap: 10, letter_spacing: 1,
    // side_open：侧栏「zb 后台」按钮的打开方式（external=系统默认浏览器
    // （缺省，独立进程零宿主开销）｜overlay=独占右侧内容区·会话完全让位｜
    // fullscreen=ZCode 全幅·会话缩右下角浮动卡片｜embedded=与内置浏览器并列），
    // 与后端 defaultStatusbarConfig 同值（2026-12-01 缺省 overlay→external：
    // 内嵌各档把完整 zb UI 挂进 ZCode 宿主窗口、与其主线程竞争，实测特别卡）；
    // 不参与样式渲染。
    side_open: 'external' };
  // side_open 合法取值（与后端 statusbarSideOpen* 契约同值；normalizeCfg 与
  // validate 共用，防两处漂移）
  const SIDE_OPEN_VALUES = ['overlay', 'fullscreen', 'embedded', 'external'];
  // 取消「自动」时回填的最近一次自定义色（初值=旧版默认琥珀，经验上的安全回退）
  let lastCustom = '#e8c878';
  // 预设下拉候选（settings.html option value 同源）；非预设值落 __custom__。
  const PRESETS = ['Consolas', "'Cascadia Code'", "'JetBrains Mono'", "'Courier New'", 'monospace'];

  let cur = Object.assign({}, DEFAULTS); // 受控表单单一事实源（保存=全量六键）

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
      letter_spacing: intIn(c.letter_spacing, DEFAULTS.letter_spacing, -2, 10),
      // 非法/缺失取值（含旧配置文件无此键）一律回缺省，表单恒为合法取值；
      // 已存的合法值（含 embedded/external）原样回填，不替用户改选择
      side_open: SIDE_OPEN_VALUES.indexOf(c.side_open) >= 0 ? c.side_open : DEFAULTS.side_open
    };
  }
  function validate(v) {
    if (v.color !== '' && !(HEX_RE.test(v.color) || RGB_RE.test(v.color))) return '颜色须空串（自动）或 #RGB 十六进制 / rgb()/rgba() 表达式';
    if (Array.from(v.font_family).length > 80) return '字体须 ≤80 字符';
    if (!Number.isInteger(v.font_size) || v.font_size < 8 || v.font_size > 20) return '大小须 8~20 整数';
    if (!Number.isInteger(v.gap) || v.gap < 0 || v.gap > 40) return '间隔须 0~40 整数';
    if (!Number.isInteger(v.letter_spacing) || v.letter_spacing < -2 || v.letter_spacing > 10) return '字距须 -2~10 整数';
    if (SIDE_OPEN_VALUES.indexOf(v.side_open) < 0) return '打开方式须为 独占右侧内容区 / ZCode 全幅 / 与内置浏览器并列 / 系统默认浏览器';
    return '';
  }
  // type=color 只认 #rrggbb：6 位原样、3 位扩位；rgb() 等形态无等价值，返回空
  // 串=取色器维持原值（文本框仍是保存值单一事实源）。
  function toHex6(c) {
    let m = /^#([0-9a-fA-F]{6})$/.exec(c);
    if (m) return '#' + m[1];
    m = /^#([0-9a-fA-F]{3})$/.exec(c);
    if (m) return '#' + m[1].split('').map(x => x + x).join('');
    return '';
  }

  function syncForm() {
    const auto = !cur.color;
    autoEl.checked = auto;
    colorEl.disabled = auto;
    colorTextEl.disabled = auto;
    if (!auto) {
      const h = toHex6(cur.color);
      if (h) colorEl.value = h;
      colorTextEl.value = cur.color;
    }
    fontSelEl.value = PRESETS.indexOf(cur.font_family) >= 0 ? cur.font_family : '__custom__';
    fontCustomEl.value = cur.font_family;
    fsEl.value = cur.font_size; fsV.textContent = cur.font_size;
    gapEl.value = cur.gap; gapV.textContent = cur.gap;
    lsEl.value = cur.letter_spacing; lsV.textContent = cur.letter_spacing;
    sideOpenEl.value = cur.side_open;
  }
  function refreshSave() {
    const err = validate(cur);
    saveBtn.disabled = !!err;
    noticeEl.textContent = err;
  }

  function loadConfig() {
    ZB.api.get('/api/statusbar/config').then(r => {
      if (!r.ok) {
        noticeEl.textContent = '配置读取失败：' + ((r.data && r.data.error) || ('HTTP ' + r.code));
        return;
      }
      cur = normalizeCfg(r.data && r.data.config);
      syncForm();
      refreshSave();
    }).catch(e => { noticeEl.textContent = '配置读取失败: ' + e; });
  }

  // —— 事件绑定（控件受控：任何变动先写 cur 再校验） ——
  // 颜色输入只在非自动档生效；任何合法自定义色都记入 lastCustom（取消自动时回填）。
  colorEl.addEventListener('input', () => {
    cur.color = colorEl.value;
    colorTextEl.value = cur.color;
    lastCustom = cur.color;
    refreshSave();
  });
  colorTextEl.addEventListener('input', () => {
    cur.color = colorTextEl.value.trim();
    const h = toHex6(cur.color);
    if (h) colorEl.value = h;
    if (HEX_RE.test(cur.color) || RGB_RE.test(cur.color)) lastCustom = cur.color;
    refreshSave();
  });
  autoEl.addEventListener('change', () => {
    if (autoEl.checked) {
      cur.color = '';
    } else {
      cur.color = lastCustom;
      colorTextEl.value = cur.color;
      const h = toHex6(cur.color);
      if (h) colorEl.value = h;
    }
    colorEl.disabled = autoEl.checked;
    colorTextEl.disabled = autoEl.checked;
    refreshSave();
  });
  fontSelEl.addEventListener('change', () => {
    if (fontSelEl.value === '__custom__') return; // 切到自定义档：值待文本框输入
    cur.font_family = fontSelEl.value;
    fontCustomEl.value = cur.font_family;
    refreshSave();
  });
  fontCustomEl.addEventListener('input', () => {
    cur.font_family = fontCustomEl.value;
    fontSelEl.value = PRESETS.indexOf(cur.font_family) >= 0 ? cur.font_family : '__custom__';
    refreshSave();
  });
  fsEl.addEventListener('input', () => {
    cur.font_size = Number(fsEl.value); fsV.textContent = fsEl.value; refreshSave();
  });
  gapEl.addEventListener('input', () => {
    cur.gap = Number(gapEl.value); gapV.textContent = gapEl.value; refreshSave();
  });
  lsEl.addEventListener('input', () => {
    cur.letter_spacing = Number(lsEl.value); lsV.textContent = lsEl.value; refreshSave();
  });
  // 侧栏按钮打开方式：下拉四档，改即写 cur（afterChange 只重算可保存性）
  sideOpenEl.addEventListener('change', () => {
    cur.side_open = sideOpenEl.value; refreshSave();
  });
  saveBtn.addEventListener('click', async () => {
    if (saveBtn.disabled) return;
    saveBtn.disabled = true;
    noticeEl.textContent = '保存中…';
    const r = await ZB.api.post('/api/statusbar/config', {
      color: cur.color, font_family: cur.font_family,
      font_size: cur.font_size, gap: cur.gap, letter_spacing: cur.letter_spacing,
      side_open: cur.side_open
    });
    if (r.ok && r.data && r.data.ok) {
      // 回显：以服务端落盘后的配置为准回填表单（含侧栏按钮打开方式；与
      // 「恢复默认」同走 syncForm——服务端对非法/缺省键有归一）
      if (r.data.config) cur = normalizeCfg(r.data.config);
      syncForm();
    }
    // 回执三分支优先级：成功回执 > 前端校验错 > 后端错误串（保存按钮可用
    // 性恒由校验单独定，与文案解耦）。
    const verr = validate(cur);
    saveBtn.disabled = !!verr;
    noticeEl.textContent = (r.ok && r.data && r.data.ok) ? '已保存，状态条 ≤10s 自动生效'
      : (verr || ('保存失败：' + ((r.data && r.data.error) || 'HTTP ' + r.code)));
  });
  // 恢复默认覆盖已存配置：两段式确认（ZB.arm，IAB 无原生 confirm 红线）。
  resetBtn.addEventListener('click', async () => {
    if (!ZB.arm(resetBtn, '确认恢复默认？')) return;
    const r = await ZB.api.post('/api/statusbar/config', Object.assign({}, DEFAULTS));
    if (r.ok && r.data && r.data.ok) {
      cur = normalizeCfg(r.data && r.data.config);
      syncForm();
    }
    const verr = validate(cur);
    saveBtn.disabled = !!verr;
    noticeEl.textContent = (r.ok && r.data && r.data.ok) ? '已恢复默认，状态条 ≤10s 自动生效'
      : (verr || ('恢复失败：' + ((r.data && r.data.error) || 'HTTP ' + r.code)));
  });

  loadConfig();
}

// —— 模型上下文上限卡（2026-11-26 批次 B′，2026-11-29 自 /statusbar 迁入）：
//    ZCode provider_config.json 的 contextWindow 读写面。压缩点公式与后端
//    ctxCompactPoint/补丁脚本同源：W − min(maxOutputTokens??32000,
//    max(21000, ⌊8%·W⌋)) − 13000；行内重算仅作输入即时预览，落盘值以后端回读
//    为准。文件不存在（exists=false）只读提示禁代建——半截 provider_config.json
//    会让自定义 provider 从 ZCode 消失（后端 POST 同守此线，双保险）。 ——
function initCtxWindow() {
  const listEl = $id('sb-ctx-list');
  if (!listEl) return;
  const noticeEl = $id('sb-ctx-notice');
  const modelEl = $id('sb-ctx-model');
  const provEl = $id('sb-ctx-provider');
  const winEl = $id('sb-ctx-win');
  const addBtn = $id('sb-ctx-add');
  const CTX_MIN = 48000, CTX_MAX = 10000000;
  let fileExists = true;
  let providers = [];
  function compactPoint(w, maxOut) {
    const mo = (maxOut == null || maxOut <= 0) ? 32000 : maxOut;
    let lo = Math.floor(w * 8 / 100);
    if (lo < 21000) lo = 21000;
    return w - Math.min(mo, lo) - 13000;
  }
  function fmtTok(n) {
    if (n >= 1000000) return (Math.round(n / 100000) / 10) + 'M';
    if (n >= 10000) return Math.round(n / 1000) + 'K';
    return String(n);
  }
  function winValid(v) {
    return Number.isInteger(v) && v >= CTX_MIN && v <= CTX_MAX;
  }
  function rowMaxOut(row) {
    return row.dataset.maxout === '' ? null : Number(row.dataset.maxout);
  }
  // 行内编辑回显：值合法才显示压缩点；有变（≠落盘值）才亮保存按钮。
  function refreshRow(row) {
    const v = Number(row.querySelector('input.sb-ctxwin').value);
    const ok = winValid(v);
    row.querySelector('.sb-ctxcp').textContent =
      ok ? ('压缩点 ≈ ' + fmtTok(compactPoint(v, rowMaxOut(row)))) : '压缩点 —';
    row.querySelector('button.sb-ctxsave').disabled = !ok || v === Number(row.dataset.win);
  }
  function rowHTML(r) {
    const win = r.context_window;
    const compact = win == null ? null : compactPoint(win, r.max_output_tokens);
    return '<div class="sb-ctxrow" data-model="' + ZB.esc(r.model_id) +
      '" data-provider="' + ZB.esc(r.provider_id || '') +
      '" data-win="' + (win == null ? '' : win) +
      '" data-maxout="' + (r.max_output_tokens == null ? '' : r.max_output_tokens) + '">' +
      '<span class="sb-ctxid"><span class="mono">' + ZB.esc(r.model_id) + '</span>' +
      (r.provider_id ? '<span class="pill gray">' + ZB.esc(r.provider_id) + '</span>' : '') + '</span>' +
      '<input type="number" class="sb-num mono sb-ctxwin" min="' + CTX_MIN + '" max="' + CTX_MAX +
      '" step="1000" value="' + (win == null ? '' : win) + '" placeholder="未配置" title="contextWindow（48000~10000000 整数）">' +
      '<span class="sub sb-ctxcp" style="margin:0">' +
      (compact == null ? '压缩点 —' : '压缩点 ≈ ' + fmtTok(compact)) + '</span>' +
      '<button type="button" class="btn sm sb-ctxsave" disabled>保存</button>' +
      '</div>';
  }
  function syncProvSelect() {
    provEl.innerHTML = '<option value="">（不指定 provider）</option>' +
      providers.map(p => '<option value="' + ZB.esc(p.id) + '">' + ZB.esc(p.name) + '</option>').join('');
  }
  function refreshAdd() {
    let err = '';
    const m = modelEl.value.trim();
    const w = winEl.value === '' ? NaN : Number(winEl.value);
    if (!fileExists) err = '未找到 provider_config.json，本页不提供新建';
    else if (m && m.length > 200) err = '模型名 ≤200 字符';
    else if (winEl.value !== '' && !winValid(w)) err = '上限须 ' + CTX_MIN + '~' + CTX_MAX + ' 的整数';
    addBtn.disabled = !!err || !m || !winValid(w);
    noticeEl.textContent = err;
  }
  function loadCtx() {
    ZB.api.get('/api/statusbar/ctxwindow').then(r => {
      if (!(r.ok && r.data && r.data.ok)) {
        fileExists = false;
        listEl.innerHTML = '<div class="sub">读取失败：' +
          ZB.esc((r.data && r.data.error) || 'HTTP ' + r.code) + '</div>';
        refreshAdd();
        return;
      }
      fileExists = !!r.data.exists;
      providers = r.data.providers || [];
      if (!fileExists) {
        listEl.innerHTML = '<div class="sub">未找到 <span class="mono">~/.zcode/v2/provider_config.json</span>' +
          '（ZCode 尚未创建 provider 配置）——为防生成半截配置挤掉自定义 provider，本页不提供新建。</div>';
      } else {
        const rules = r.data.rules || [];
        listEl.innerHTML = rules.length ? rules.map(rowHTML).join('')
          : '<div class="sub">provider_config.json 存在，但尚无模型级规则（providerModelRules 为空）。</div>';
      }
      syncProvSelect();
      refreshAdd();
    }).catch(e => {
      listEl.innerHTML = '<div class="sub">读取失败：' + ZB.esc(String(e)) + '</div>';
    });
  }
  listEl.addEventListener('input', ev => {
    const inp = ev.target.closest('input.sb-ctxwin');
    if (inp) refreshRow(inp.closest('.sb-ctxrow'));
  });
  listEl.addEventListener('click', async ev => {
    const btn = ev.target.closest('button.sb-ctxsave');
    if (!btn || btn.disabled) return;
    const row = btn.closest('.sb-ctxrow');
    const v = Number(row.querySelector('input.sb-ctxwin').value);
    if (!winValid(v)) return;
    btn.disabled = true;
    noticeEl.textContent = '保存中…';
    const body = { model_id: row.dataset.model, context_window: v };
    if (row.dataset.provider) body.provider_id = row.dataset.provider;
    const r = await ZB.api.post('/api/statusbar/ctxwindow', body);
    if (r.ok && r.data && r.data.ok) {
      noticeEl.textContent = '已保存' + (r.data.backup ? '（备份 ' + ZB.esc(r.data.backup) + '）' : '') + '，ZCode ≤10s 生效';
      loadCtx();
    } else {
      noticeEl.textContent = '保存失败：' + ZB.esc((r.data && r.data.error) || 'HTTP ' + r.code);
      refreshRow(row);
    }
  });
  modelEl.addEventListener('input', refreshAdd);
  winEl.addEventListener('input', refreshAdd);
  addBtn.addEventListener('click', async () => {
    if (addBtn.disabled) return;
    const m = modelEl.value.trim();
    const w = Number(winEl.value);
    if (!winValid(w)) return;
    addBtn.disabled = true;
    noticeEl.textContent = '保存中…';
    const body = { model_id: m, context_window: w };
    if (provEl.value) body.provider_id = provEl.value;
    const r = await ZB.api.post('/api/statusbar/ctxwindow', body);
    if (r.ok && r.data && r.data.ok) {
      modelEl.value = '';
      winEl.value = '';
      noticeEl.textContent = '已新增' + (r.data.backup ? '（备份 ' + ZB.esc(r.data.backup) + '）' : '') + '，ZCode ≤10s 生效';
      loadCtx();
    } else {
      noticeEl.textContent = '新增失败：' + ZB.esc((r.data && r.data.error) || 'HTTP ' + r.code);
      refreshAdd();
    }
  });

  loadCtx();
}

// ============================================================
// 5. 围栏规则与白名单（自 /review#guard 迁入，2026-11-29 M4）：内置规则
//    开关 + 用户正则规则 + hint 签名 + allow-paths 白名单。改动即时生效
//    （guard 每次读盘），无需重启 ZCode。字段/动作名与原页逐字一致。
// ============================================================
let guardRulesSeq = 0;

function guardTruncRunes(s, n) { // rune 安全截断（中文/emoji 不撕裂字节）
  const arr = Array.from(String(s || ''));
  return arr.length <= n ? arr.join('') : arr.slice(0, n).join('') + '…';
}
// v15 条6：围栏描述关键字高亮——esc 后按危险词集合单趟包 <b class="hl">
// （theme.css b.hl 七主题 cyan-b 令牌）。英文词带 \b 词边界（防 taskkill
// 误命中 ask）；中文子串直配。词表不含任何 HTML 实体名片段，esc 后文本安全；
// 单趟 replace 无嵌套。只用于正文 td——pill 的 title 属性是纯文本不解析 HTML。
const GUARD_HL_RE = /(\bdeny\b|\bask\b|\btoken\b|删除|路径|命令|白名单|项目外|写入|拦截|密钥|危险)/ig;
function guardHL(text) {
  return ZB.esc(text || '').replace(GUARD_HL_RE, '<b class="hl">$1</b>');
}
// GET /api/guard/rules 清单 + POST 四动作（toggle_builtin/add_user/
// toggle_user/remove_user，写接口经 ZB.api.post 自动带 X-ZB-Token）。
function guardRulePost(payload, done) {
  const el = $id('guard-rules-content');
  ZB.api.post('/api/guard/rules', payload).then(r => {
    if (!r.ok) {
      // 错误行插容器顶（无全局 toast 机制；成功重渲染自然清除）。
      el.insertAdjacentHTML('afterbegin',
        '<div class="empty" style="margin:0 0 8px"><p>规则操作失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>');
      return;
    }
    renderGuardRules(r.data); // 回显=更新后完整清单（单一渲染源）
    if (done) done();
  }).catch(e => {
    el.insertAdjacentHTML('afterbegin',
      '<div class="empty" style="margin:0 0 8px"><p>规则操作请求失败: ' + ZB.esc(String(e)) + '</p></div>');
  });
}
function renderGuardRules(data) {
  const el = $id('guard-rules-content');
  if (!el) return;
  data = data || {};
  const builtin = data.builtin || [];
  const users = data.user_rules || [];
  const hints = data.hints || [];
  if (!builtin.length && !users.length && !hints.length) {
    el.innerHTML = '<div class="empty"><p>规则文件尚未创建（zb rule add 或本页添加首条用户规则时生成）</p></div>';
    return;
  }
  // 内置开关：pill.click 点击切换（绿=启用/灰=停用），title 带描述。
  const bpills = builtin.map(b =>
    '<span class="pill click ' + (b.enabled ? 'green' : 'gray') + '" data-gbtoggle="' + ZB.esc(b.id) + '"' +
    ' title="' + ZB.esc(b.desc || '') + '">' + ZB.esc(b.id) + ' ' + (b.enabled ? 'on' : 'off') +
    ' · ' + ZB.esc(b.hits) + '</span>').join(' ');
  // 用户规则表：id/动作/工具/正则（截断+title 全文）/来源/命中/启停+删除。
  const urows = users.map(u =>
    '<tr><td class="mono">' + ZB.esc(u.id || '?') + '</td>' +
    '<td><span class="pill ' + (u.kind === 'deny' ? 'red' : 'orange') + '">' + ZB.esc(u.kind) + '</span></td>' +
    '<td>' + ZB.esc(u.tool) + '</td>' +
    '<td class="mono" style="font-size:0.75rem" title="' + ZB.esc(u.pattern || '') + '">' + ZB.esc(guardTruncRunes(u.pattern, 40)) + '</td>' +
    '<td title="' + ZB.esc(u.reason || '') + '">' + guardHL(guardTruncRunes(u.reason || '', 40)) + '</td>' +
    '<td>' + ZB.esc(u.source) + (u.lesson_id ? ' #' + ZB.esc(u.lesson_id) : '') + '</td>' +
    '<td>' + ZB.esc(u.hits) + '</td>' +
    '<td><button type="button" class="btn ghost sm" data-gutoggle="' + ZB.esc(u.id) + '" data-on="' + (u.enabled ? '1' : '0') + '">' +
    (u.enabled ? '停用' : '启用') + '</button> ' +
    '<button type="button" class="btn ghost sm" data-guremove="' + ZB.esc(u.id) + '">删除</button></td></tr>').join('');
  // hint 签名表：只读（增删走 zb rule / 规则文件——管理面不开放）；签名/注入
  // 文案去 JS 硬截断，全文直出 + .grules CSS ellipsis（title 悬停全文）。
  const hrows = hints.map(h =>
    '<tr><td class="mono">' + ZB.esc(h.id || '?') + '</td>' +
    '<td class="mono" style="font-size:0.75rem" title="' + ZB.esc(h.signature || '') + '">' + ZB.esc(h.signature || '') + '</td>' +
    '<td title="' + ZB.esc(h.context || '') + '">' + guardHL(h.context || '') + '</td>' +
    '<td>' + (h.lesson_id ? '#' + ZB.esc(h.lesson_id) : '—') + '</td>' +
    '<td class="num">' + ZB.esc(h.hits) + '</td></tr>').join('');
  el.innerHTML =
    '<div class="lbl" style="color:var(--ink-2);font-size:0.78125rem;margin:2px 0 6px">内置规则（点击开关）</div>' +
    '<div class="pillrow" style="max-width:none">' + (bpills || '<span class="sid">—</span>') + '</div>' +
    '<div class="lbl" style="color:var(--ink-2);font-size:0.78125rem;margin:12px 0 6px">用户规则</div>' +
    '<div class="tablewrap"><table>' +
    '<thead><tr><th>id</th><th>动作</th><th>工具</th><th>正则</th><th>理由</th><th>来源</th><th>命中</th><th>操作</th></tr></thead>' +
    '<tbody>' + (urows || '<tr><td colspan="8" class="sid">无用户规则</td></tr>') + '</tbody></table></div>' +
    '<div class="lbl" style="color:var(--ink-2);font-size:0.78125rem;margin:12px 0 6px">hint 恰时注入签名</div>' +
    '<div class="tablewrap"><table class="grules">' +
    '<thead><tr><th>id</th><th>签名</th><th>注入文案</th><th>教训</th><th class="num">命中</th></tr></thead>' +
    '<tbody>' + (hrows || '<tr><td colspan="5" class="sid">无 hint</td></tr>') + '</tbody></table></div>';
}
function loadGuardRules() {
  const el = $id('guard-rules-content');
  if (!el) return;
  const seq = ++guardRulesSeq;
  el.innerHTML = '<div class="skeleton" style="height:120px"></div>';
  ZB.api.get('/api/guard/rules').then(r => {
    if (seq !== guardRulesSeq) return;
    if (!r.ok) {
      el.innerHTML = '<div class="empty"><p>规则加载失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>';
      return;
    }
    renderGuardRules(r.data);
  }).catch(e => {
    if (seq !== guardRulesSeq) return;
    el.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>';
  });
}

// —— 路径白名单子区（allow-paths）：数据源同 /api/guard/rules 的 allow_paths
//    节（GET 免 token）；POST add_allow|remove_allow|update_allow（token 由
//    ZB.api.post 自动带）。条目以 \ 或 / 结尾=目录前缀 pill「目录」，否则=
//    文件精确 pill「文件」。行内编辑原位改写（免删了重加）；删除两段式确认。
//    事件委托挂静态容器（renderGuardAllow 重建内部按钮/输入框，委托不丢）。 ——
let guardAllowSeq = 0;
// guardAllowLast 最近快照（编辑态切换/取消就地重渲染，零网络）；
// guardAllowEdit 编辑行下标（-1=无编辑态）——容器重渲染后编辑态由此恢复。
let guardAllowLast = null, guardAllowEdit = -1;

// 目录性判定：尾分隔符（\ 或 /）=目录前缀，否则文件精确——与后端
// guard.AllowDirEntry 同口径镜像（粒度 pill 与删除确认文案共用）。
function guardAllowIsDir(p) {
  const s = String(p || '').trim();
  return s.slice(-1) === '/' || s.slice(-1) === '\\';
}
function guardAllowPost(payload) {
  const el = $id('guard-allow');
  ZB.api.post('/api/guard/rules', payload).then(r => {
    if (!r.ok) {
      // 400/404 错误原文内联提示（插容器顶不重建输入框——用户可就地
      // 改路径重试；成功重渲染自然清除）。
      el.insertAdjacentHTML('afterbegin',
        '<div class="empty" style="margin:0 0 8px"><p>白名单操作失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>');
      return;
    }
    renderGuardAllow(r.data); // 回显=更新后完整清单（交互闭环：免手动刷新）
  }).catch(e => {
    el.insertAdjacentHTML('afterbegin',
      '<div class="empty" style="margin:0 0 8px"><p>白名单操作请求失败: ' + ZB.esc(String(e)) + '</p></div>');
  });
}
function renderGuardAllow(data) {
  const el = $id('guard-allow');
  if (!el) return;
  guardAllowLast = data;
  const paths = (data && data.allow_paths) || [];
  const rows = paths.map((p, i) => {
    if (i === guardAllowEdit) {
      // 编辑行：路径格并跨两列变输入框（预填现值），操作格=保存/取消。
      return '<tr><td colspan="2" style="padding:3px">' +
        '<input type="text" id="guard-allow-edit" class="mono" value="' + ZB.esc(p) + '" style="width:100%;box-sizing:border-box;font-size:0.75rem"></td>' +
        '<td style="white-space:nowrap">' +
        '<button type="button" class="btn ghost sm" data-gaedit="' + ZB.esc(p) + '">保存</button> ' +
        '<button type="button" class="btn ghost sm" id="guard-allow-edit-cancel">取消</button></td></tr>';
    }
    return '<tr><td class="mono" style="font-size:0.75rem;word-break:break-all">' + ZB.esc(p) + '</td>' +
      '<td><span class="pill ' + (guardAllowIsDir(p) ? 'cyan' : 'gray') + '">' +
      (guardAllowIsDir(p) ? '目录' : '文件') + '</span></td>' +
      '<td style="white-space:nowrap"><button type="button" class="btn ghost sm" data-gaedit-start="' + i + '">编辑</button> ' +
      '<button type="button" class="btn ghost sm" data-garemove="' + ZB.esc(p) + '">删除</button></td></tr>';
  }).join('');
  el.innerHTML =
    '<div class="tablewrap"><table>' +
    '<thead><tr><th>路径</th><th>粒度</th><th>操作</th></tr></thead>' +
    '<tbody>' + (rows || '<tr><td colspan="3" class="sid">无白名单条目（添加后该路径的项目外写入/删除不再弹确认）</td></tr>') + '</tbody></table></div>' +
    '<div style="display:flex;gap:8px;margin-top:10px;flex-wrap:wrap">' +
    '<input type="text" id="guard-allow-input" class="mono" placeholder="绝对路径或 ~/；已存在目录自动补尾分隔符；不存在时以 \\ 或 / 结尾=目录" style="flex:1;min-width:260px">' +
    '<button type="button" class="btn ghost sm" id="guard-allow-add">添加</button></div>';
}
function guardAllowSubmit() {
  const el = $id('guard-allow');
  const input = el && el.querySelector('#guard-allow-input');
  if (!input) return;
  // 校验单源在后端（相对路径/空值/重复 400 原文内联提示），前端只透传。
  guardAllowPost({ action: 'add_allow', path: input.value.trim() });
}
function loadGuardAllow() {
  const el = $id('guard-allow');
  if (!el) return;
  const seq = ++guardAllowSeq; // 竞态守卫（guardRulesSeq 同款）
  el.innerHTML = '<div class="skeleton" style="height:120px"></div>';
  ZB.api.get('/api/guard/rules').then(r => {
    if (seq !== guardAllowSeq) return;
    if (!r.ok) {
      el.innerHTML = '<div class="empty"><p>白名单加载失败（' + r.code + '）：' +
        ZB.esc(r.data && r.data.error ? r.data.error : '请求失败') + '</p></div>';
      return;
    }
    renderGuardAllow(r.data);
  }).catch(e => {
    if (seq !== guardAllowSeq) return;
    el.innerHTML = '<div class="empty"><p>请求失败: ' + ZB.esc(String(e)) + '</p></div>';
  });
}
function initGuardSettings() {
  const rulesEl = $id('guard-rules-content');
  const allowEl = $id('guard-allow');
  if (!rulesEl || !allowEl) return;
  // 事件委托一份挂静态容器（renderX 重建内部按钮，委托不随子节点重建丢失）。
  rulesEl.addEventListener('click', ev => {
    const bt = ev.target.closest('[data-gbtoggle]');
    if (bt) {
      const id = bt.getAttribute('data-gbtoggle');
      const on = bt.classList.contains('green'); // 当前启用→切为停用
      guardRulePost({ action: 'toggle_builtin', id: id, enabled: !on });
      return;
    }
    const ut = ev.target.closest('[data-gutoggle]');
    if (ut) {
      guardRulePost({ action: 'toggle_user', id: ut.getAttribute('data-gutoggle'), enabled: ut.getAttribute('data-on') !== '1' });
      return;
    }
    const ur = ev.target.closest('[data-guremove]');
    if (ur) {
      const id = ur.getAttribute('data-guremove');
      // 两段式确认（ZB.arm，IAB 无原生 confirm）——删除规则不可撤销。
      if (!ZB.arm(ur, '确认删除？')) return;
      guardRulePost({ action: 'remove_user', id: id });
    }
  });
  allowEl.addEventListener('click', ev => {
    if (ev.target.closest('#guard-allow-add')) {
      guardAllowSubmit();
      return;
    }
    const es = ev.target.closest('[data-gaedit-start]');
    if (es) {
      // 就地切编辑态（快照重渲染零网络），预填现值全选便改。
      guardAllowEdit = +es.getAttribute('data-gaedit-start');
      renderGuardAllow(guardAllowLast);
      const inp = $id('guard-allow').querySelector('#guard-allow-edit');
      if (inp) { inp.focus(); inp.select(); }
      return;
    }
    const sv = ev.target.closest('[data-gaedit]');
    if (sv) {
      // 保存：update_allow 原位改写（服务端单次落盘）；失败内联提示且编辑
      // 行 DOM 未重建，可就地改值重试（与添加失败同体验）。
      const inp = $id('guard-allow').querySelector('#guard-allow-edit');
      if (!inp) return;
      guardAllowEdit = -1;
      guardAllowPost({ action: 'update_allow', path: sv.getAttribute('data-gaedit'), new_path: inp.value.trim() });
      return;
    }
    if (ev.target.closest('#guard-allow-edit-cancel')) {
      guardAllowEdit = -1;
      renderGuardAllow(guardAllowLast);
      return;
    }
    const rm = ev.target.closest('[data-garemove]');
    if (rm) {
      const p = rm.getAttribute('data-garemove');
      // 两段式确认（ZB.arm，IAB 无原生 confirm）——删除后该路径恢复弹确认。
      if (!ZB.arm(rm, '确认删除？')) return;
      guardAllowPost({ action: 'remove_allow', path: p });
    }
  });
  allowEl.addEventListener('keydown', ev => {
    if (ev.key === 'Enter' && ev.target.id === 'guard-allow-input') {
      ev.preventDefault(); // 回车触发添加（不提交表单——本页无 form）
      guardAllowSubmit();
    }
    if (ev.key === 'Enter' && ev.target.id === 'guard-allow-edit') {
      ev.preventDefault(); // 编辑行回车=保存（.click() IAB 可靠）
      const sv = $id('guard-allow').querySelector('[data-gaedit]');
      if (sv) sv.click();
    }
    if (ev.key === 'Escape' && ev.target.id === 'guard-allow-edit') {
      guardAllowEdit = -1; // Esc=取消编辑
      renderGuardAllow(guardAllowLast);
    }
  });
  loadGuardRules();
  loadGuardAllow();
}

// ============================================================
// 6. 界面：全局每页条数（localStorage，浏览器即时生效）
//    主题改由 topbar #theme-btn 提供（2026-11-29）——设置页不再重复主题卡。
// ============================================================
function renderUI() {
  const box = $id('ui-body');
  const sizes = (ZB.pageSizeOpts || [10, 20]).map(n =>
    '<option value="' + n + '"' + (ZB.getPageSize() === n ? ' selected' : '') + '>' + n + '</option>').join('');
  box.innerHTML =
    '<div class="setrow"><label for="set-pagesize">每页条数：</label>' +
    '<select id="set-pagesize" class="pagesize-sel" aria-label="每页条数">' + sizes + '</select>' +
    '<span class="hint">全站列表共用（10/20 两档），已打开的其它页刷新后生效</span></div>';
  box.querySelector('#set-pagesize').addEventListener('change', ev => {
    ZB.setPageSize(Number(ev.target.value));
  });
}

// ============================================================
// 7. 子代理（M1/M2 后端已就绪）：并发/后台开关 + agent 模型钉扎
// ============================================================
// 文案纪律（计划领域致命项 5）：max_concurrency 只限「同一轮并行发起的
// 工具/Agent 调用数」，不限制已后台运行的子代理；「关 always background
// 后前台 Agent 占槽位从而限在飞数」是代码路径推定、未真机验证，UI 如实标注。
function itemPathHint(item) {
  const small = '<span class="hint">' + ZB.esc(item.path || '') + '</span>';
  if (item.warning) return small + ' <span class="pill orange">' + ZB.esc(item.warning) + '</span>';
  return small + (item.configured
    ? ' <span class="pill green">已显式配置</span>'
    : ' <span class="pill gray">未配置 · 缺省 ' + ZB.esc(String(item.default)) + '</span>');
}

function renderSubagent(d, notice) {
  const box = $id('subagent-body');
  const mc = d.max_concurrency || {};
  const ab = d.always_background || {};
  const mcVal = (mc.value === null || mc.value === undefined) ? 10 : mc.value;
  const abVal = ab.value === undefined ? true : !!ab.value;
  box.innerHTML =
    '<div class="setgroup"><div class="setgroup-title">同轮并发与后台</div>' +
    '<div class="setrow"><label for="sub-max">同轮工具并发上限 max_concurrency：</label>' +
    '<input type="number" id="sub-max" min="1" step="1" value="' + ZB.esc(String(mcVal)) + '" style="width:6rem">' +
    '<button class="btn ghost" id="sub-max-clear" type="button">删键恢复缺省</button></div>' +
    '<div class="setrow"><span class="hint">只限「同一轮并行发起的工具/Agent 调用数」（缺省 ' + ZB.esc(String(mc.default)) + '）；不限制已后台运行的子代理数。</span>' +
    itemPathHint(mc) + '</div>' +
    '<div class="setrow"><label class="switch" title="子代理总是后台运行">' +
    '<input type="checkbox" id="sub-bg"' + (abVal ? ' checked' : '') + '><span class="track"></span></label>' +
    '<span><b>子代理总是后台运行</b> <span class="sid">agentAlwaysBackgroundEnabled</span></span>' +
    '<button class="btn ghost" id="sub-bg-clear" type="button">删键恢复缺省</button></div>' +
    '<div class="setrow"><span class="hint">关闭后：前台 Agent 调用占用同轮工具槽位，「在飞子代理数才受槽位约束」——代码路径推定、未真机验证（ZCode 缺省开启）。</span></div>' +
    '<div class="setrow">' + itemPathHint(ab) + '</div>' +
    '<div class="setrow"><button class="btn" id="sub-save" type="button">保存并发设置</button>' +
    '<span class="hint">写前自动备份 .bak-&lt;时间戳&gt;；ZCode 重启后生效</span></div></div>' +
    '<div class="status" id="sub-status" style="margin:6px 0 0"></div>';
  bindSubagent(box);
  if (notice) $id('sub-status').textContent = notice;
}

function bindSubagent(box) {
  const st = $id('sub-status');
  const save = payload => {
    st.textContent = '保存中…';
    ZB.api.post('/api/settings/subagent', payload).then(r => {
      if (!r.ok) { st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误'); return; }
      const d = r.data || {};
      const bak = d.backup ? '；备份 ' + d.backup : '';
      refreshSubagent('已保存' + bak + '；需重启 ZCode 生效');
    }).catch(e => { st.textContent = '请求失败: ' + e; });
  };
  box.querySelector('#sub-save').addEventListener('click', () => {
    const raw = box.querySelector('#sub-max').value.trim();
    const n = Number(raw);
    if (raw === '' || !Number.isInteger(n) || n <= 0) { st.textContent = '并发上限须为 >0 的整数（删除该键请点「删键恢复缺省」）'; return; }
    save({ max_concurrency: n, always_background: box.querySelector('#sub-bg').checked });
  });
  // null=删键恢复 ZCode 客户端缺省（后端契约：缺省字段不改，null 删键）。
  box.querySelector('#sub-max-clear').addEventListener('click', () => { save({ max_concurrency: null }); });
  box.querySelector('#sub-bg-clear').addEventListener('click', () => { save({ always_background: null }); });
}

function refreshSubagent(notice) {
  ZB.api.get('/api/settings/subagent').then(r => {
    if (!r.ok) { $id('subagent-body').innerHTML = errHTML('子代理设置', r.data && r.data.error || ('HTTP ' + r.code)); return; }
    renderSubagent(r.data, notice);
  }).catch(e => { $id('subagent-body').innerHTML = errHTML('子代理设置', e); });
}

function renderSubagentModels(d, notice) {
  const box = $id('subagent-models');
  const agents = d.agents || [];
  const cands = d.candidates || [];
  const levels = d.thought_levels || [];
  const levelsHint = levels.length
    ? 'thought_level 白名单：' + ZB.esc(levels.join(' / '))
    : 'thought_level 为任意非空字符串（ZCode 当前无枚举校验，未核验）';
  let html = '<div class="setgroup"><div class="setgroup-title">Agent 模型钉扎</div>' +
    '<div class="hint">model 写 frontmatter 的 <span class="mono">model:</span>，须为 provider/model 形态（含 /）；' +
    'model 与 thought_level 必须成对写入（只给一个后端 400）；' + levelsHint + '。</div>' +
    '<datalist id="set-model-candidates">' +
    cands.map(c => '<option value="' + ZB.esc(c.id) + '"></option>').join('') + '</datalist>';
  if (!agents.length) {
    html += '<div class="muted" style="margin:0.5rem 0">未发现 ~/.zcode/agents/*.md（目录不存在或为空）</div>';
  } else {
    html += agents.map(a =>
      '<div class="setrow" data-agent="' + ZB.esc(a.name) + '">' +
      '<span class="mono" style="min-width:5rem">' + ZB.esc(a.name) + '</span>' +
      '<input type="text" class="set-agent-model" list="set-model-candidates" value="' + ZB.esc(a.model || '') + '" placeholder="provider/model" style="width:16rem">' +
      '<input type="text" class="set-agent-level" value="' + ZB.esc(a.thought_level || '') + '" placeholder="thoughtLevel" style="width:9rem">' +
      '<button class="btn ghost sm" type="button" data-act="save">保存</button>' +
      '<button class="btn ghost sm" type="button" data-act="clear">清除</button>' +
      (a.has_pair ? '' : '<span class="pill orange" title="frontmatter 只有 model 或只有 thoughtLevel 之一">不成对</span>') +
      '</div>').join('');
  }
  html += '<div class="status" id="sub-models-status" style="margin:6px 0 0"></div></div>';
  box.innerHTML = html;
  bindSubagentModels(box);
  if (notice) $id('sub-models-status').textContent = notice;
}

function bindSubagentModels(box) {
  const st = $id('sub-models-status');
  // 前端提前拦截与后端同规则（model 含 /、与 thought_level 成对），避免
  // 无谓 400 往返；后端仍独立校验（双保险，禁只靠前端）。
  box.querySelectorAll('.setrow[data-agent]').forEach(row => {
    const agent = row.getAttribute('data-agent');
    const modelEl = row.querySelector('.set-agent-model');
    const levelEl = row.querySelector('.set-agent-level');
    row.querySelector('[data-act="save"]').addEventListener('click', () => {
      const model = modelEl.value.trim();
      const level = levelEl.value.trim();
      if (!model || !level) { st.textContent = 'model 与 thought_level 必须成对填写（清空钉扎请点「清除」）'; return; }
      if (model.indexOf('/') < 0) { st.textContent = 'model 须为 provider/model 形态（含 /）'; return; }
      st.textContent = '保存中…';
      ZB.api.post('/api/settings/subagent-models', { agent: agent, model: model, thought_level: level }).then(r => {
        if (!r.ok) { st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误'); return; }
        const bak = r.data && r.data.backup ? '；备份 ' + r.data.backup : '';
        refreshSubagentModels(agent + ' 已保存' + bak + '；需重启 ZCode 生效');
      }).catch(e => { st.textContent = '请求失败: ' + e; });
    });
    row.querySelector('[data-act="clear"]').addEventListener('click', function () {
      if (!ZB.arm(this, '确认清除？')) return;
      st.textContent = '清除中…';
      ZB.api.post('/api/settings/subagent-models', { agent: agent, model: '', thought_level: '' }).then(r => {
        if (!r.ok) { st.textContent = '失败(' + r.code + '): ' + ((r.data && r.data.error) || '未知错误'); return; }
        const bak = r.data && r.data.backup ? '；备份 ' + r.data.backup : '';
        refreshSubagentModels(agent + ' 已清除 model/thoughtLevel' + bak + '；需重启 ZCode 生效');
      }).catch(e => { st.textContent = '请求失败: ' + e; });
    });
  });
}

function refreshSubagentModels(notice) {
  ZB.api.get('/api/settings/subagent-models').then(r => {
    if (!r.ok) { $id('subagent-models').innerHTML = errHTML('Agent 模型列表', r.data && r.data.error || ('HTTP ' + r.code)); return; }
    renderSubagentModels(r.data, notice);
  }).catch(e => { $id('subagent-models').innerHTML = errHTML('Agent 模型列表', e); });
}

function loadSubagent() {
  refreshSubagent('');
  refreshSubagentModels('');
}

// ============================================================
// 8. 双派（子代理）三源开关：GET 回填，change 即 POST 落盘（默认关）
//    失败回滚 switch 到最近一次已确认值并静默；加载失败保持默认关。
// ============================================================
function initDualDispatchSettings() {
  const KEYS = ['scout', 'reviewer', 'architect'];
  const els = { scout: $id('dp-scout'), reviewer: $id('dp-reviewer'), architect: $id('dp-architect') };
  const noticeEl = $id('dp-notice');
  if (!els.scout || !els.reviewer || !els.architect) return;
  let cur = { scout: false, reviewer: false, architect: false };
  const apply = cfg => {
    cfg = cfg || {};
    KEYS.forEach(k => {
      cur[k] = !!cfg[k];
      els[k].checked = cur[k];
    });
  };
  const save = () => {
    const body = {};
    KEYS.forEach(k => { body[k] = els[k].checked; });
    ZB.api.post('/api/dualdispatch/config', body).then(r => {
      if (!r.ok) { apply(cur); return; } // 失败回滚，静默
      apply(r.data && r.data.config);
      if (noticeEl) noticeEl.textContent = '已保存';
    }).catch(() => { apply(cur); });
  };
  KEYS.forEach(k => { els[k].addEventListener('change', save); });
  ZB.api.get('/api/dualdispatch/config').then(r => {
    if (r.ok) apply(r.data && r.data.config);
  }).catch(() => {});
}

// ============================================================
// 入口（app.js data-page=settings 分支调用）
// ============================================================
window.initSettingsPage = function () {
  initSettingsNav(); // 先定位分区（hash/默认），再起各区数据加载
  loadScheduleAndAgent();
  renderSearch();
  initStatusbarSettings();
  initDualDispatchSettings();
  initCtxWindow();
  initGuardSettings();
  renderUI();
  loadSubagent();
};
})();
