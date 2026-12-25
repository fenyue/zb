// mock.js — zb Web UI v2 契约 mock 数据层。
// ?mock=1 时 app.js 的 api 层改读本文件（window.ZB_MOCK.serve），样式/结构
// 可脱机评审；未命中 serve 返回 null，该请求仍走真实 fetch（渐进联调）。
// 数据形状 = 计划文件「API 契约 v2」，后端（T1b/T4）实现须与此对齐；
// mock 是确定性序列（固定 seed PRNG），刷新不变。
(function () {
'use strict';

// —— 确定性 PRNG（mulberry32, seed 固定）——
function mulberry32(seed) {
  return function () {
    seed |= 0; seed = (seed + 0x6D2B79F5) | 0;
    var t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}
var rnd = mulberry32(0x5a3c71);
function ri(min, max) { return Math.floor(rnd() * (max - min + 1)) + min; }
function pick(arr) { return arr[Math.floor(rnd() * arr.length)]; }

function pad2(n) { return String(n).padStart(2, '0'); }
function dateOf(offsetDays) {
  var d = new Date();
  d.setDate(d.getDate() + offsetDays);
  return d.getFullYear() + '-' + pad2(d.getMonth() + 1) + '-' + pad2(d.getDate());
}

// ============================================================
// 错误集 / 知识库样例（领域词与快捷探索 chips 同源，搜索有真实命中）
// ============================================================
var LESSONS = [
  { entry_id: 'le-001', shard: 'windows', ref: '73', title: 'MSYS sed -i 与 GNU 行为差异',
    body: '73 | 2026-08-12 | MSYS sed -i 无备份后缀时重建符号链接，跨盘改文件丢权限 | 未查证平台差异直接套 Linux 习惯 | Windows 下 sed -i/find/ln -s 先查证再用，或改用 PowerShell .Replace()',
    hit_count: 24, date_raw: '2026-08-12', date_norm: '2026-08-12' },
  { entry_id: 'le-002', shard: 'toolchain', ref: '74', title: 'python -c 多行转义必炸',
    body: '74 | 2026-08-14 | python -c 内嵌引号/换行在 bash/cmd 双层转义下必错 | 解释器归属与引号嵌套未显式化 | 多行脚本先 Write 落文件再执行，-c 只写单行',
    hit_count: 19, date_raw: '2026-08-14', date_norm: '2026-08-14' },
  { entry_id: 'le-003', shard: 'windows', ref: '75', title: '路径含空格未加引号',
    body: '75 | 2026-08-20 | C:/Program Files 路径在 bash 拼接时被拆词 | MSYS 与 cmd 分词规则不同 | Windows 路径含空格一律双引号包裹，正斜杠写法 C:/...',
    hit_count: 31, date_raw: '2026-08-20', date_norm: '2026-08-20' },
  { entry_id: 'le-004', shard: 'cpp', ref: '76', title: 'MSVC 中文源文件 C4819',
    body: '76 | 2026-08-22 | 无 BOM UTF-8 源文件含中文注释触发 C4819 乱码 | 编译器按系统码页解码 | MSVC 一律加 /utf-8，源文件 UTF-8 无 BOM',
    hit_count: 27, date_raw: '2026-08-22', date_norm: '2026-08-22' },
  { entry_id: 'le-005', shard: 'windows', ref: '77', title: 'taskkill 杀进程树参数',
    body: '77 | 2026-08-25 | taskkill /PID 只杀单进程，子进程残留占端口 | 未区分 /T 与 /F 语义 | taskkill /PID n /T /F 杀树，先 netstat 定位再动手',
    hit_count: 12, date_raw: '2026-08-25', date_norm: '2026-08-25' },
  { entry_id: 'le-006', shard: 'toolchain', ref: '78', title: '本地联调被系统代理劫持',
    body: '78 | 2026-08-28 | localhost 请求走系统代理连不上本机服务 | 代理环境变量全局生效 | curl --noproxy 或 ProxyHandler({}) 先绕代理再查端口占用',
    hit_count: 16, date_raw: '2026-08-28', date_norm: '2026-08-28' },
  { entry_id: 'le-007', shard: 'general', ref: '79', title: 'SQLite 跨线程复用连接',
    body: '79 | 2026-09-01 | Web 框架多 worker 共享 sqlite 连接偶发 database is locked | 连接对象非线程安全 | 每请求新建连接，busy_timeout≥2000ms',
    hit_count: 21, date_raw: '2026-09-01', date_norm: '2026-09-01' },
  { entry_id: 'le-008', shard: 'windows', ref: '80', title: 'PowerShell 无 BOM ps1 按 GBK 解析炸',
    body: '80 | 2026-09-03 | PS5.1 读无 BOM UTF-8 脚本中文注释乱码执行失败 | PS5.1 默认按系统码页 | .ps1 必须 UTF-8 带 BOM；无 BOM 文本用 [IO.File]::WriteAllText',
    hit_count: 18, date_raw: '2026-09-03', date_norm: '2026-09-03' },
  { entry_id: 'le-009', shard: 'zcode', ref: '81', title: 'Edit 前置读缺失报 not-read-yet',
    body: '81 | 2026-09-05 | 会话注入内容不等于已读，直接 Edit 被拒 | 注入态与 Read 态混淆 | Edit 前必 Read 目标窗口，锚点失配先重读',
    hit_count: 44, date_raw: '2026-09-05', date_norm: '2026-09-05' },
  { entry_id: 'le-010', shard: 'general', ref: '82', title: '并发 map 读写触发运行时崩溃',
    body: '82 | 2026-09-08 | 多 goroutine 同时写 map 触发运行时崩溃 | 未加锁的共享 map | 用 sync.RWMutex 或 channel 串行化',
    hit_count: 9, date_raw: '2026-09-08', date_norm: '2026-09-08' },
  { entry_id: 'le-011', shard: 'general', ref: '83', title: '对照组与被测不同构制造假矛盾',
    body: '83 | 2026-09-10 | SQL 对照组 FROM 手打漏表别名，与被测等价却行为不同出假矛盾 | 对照组未从被测复制改造 | 对照实验 baseline 必须复制改造，禁手打重写',
    hit_count: 15, date_raw: '2026-09-10', date_norm: '2026-09-10' },
  { entry_id: 'le-012', shard: 'general', ref: '84', title: 'taskkill 按镜像名误杀同名进程',
    body: '84 | 2026-09-11 | 沙箱清理 taskkill //IM 把真实 serve 一并杀死致 MCP 断连 | 按镜像名通杀无实例甄别 | 多实例环境按 PID 定点清理（netstat 端口反查）',
    hit_count: 21, date_raw: '2026-09-11', date_norm: '2026-09-11' },
  { entry_id: 'le-013', shard: 'cpp', ref: '85', title: '数学公式实现只过官方向量不够',
    body: '85 | 2026-09-11 | CIEDE2000 边界色相差 181 度才暴露 hbar 分支错 | 官方向量集恰好不覆盖边界邻域 | 数学实现除官方向量外加大规模随机对拍与显式边界值',
    hit_count: 12, date_raw: '2026-09-11', date_norm: '2026-09-11' }
];

var KNOWLEDGE = [
  { id: 1, entry_id: 'kn-001', shard: 'windows', title: 'MSYS / Git Bash 路径归一化',
    aliases: 'MSYS; Git Bash; 路径转换',
    summary: 'rg 输出反斜杠路径，与 MSYS 工具混管道前先归一化为正斜杠。',
    body: 'rg 输出 Windows 反斜杠路径；MSYS 工具（grep/sort）混管道前用 ${var//\\\\//} 归一化。\n跨平台脚本路径统一正斜杠 + 引号包裹。' },
  { id: 2, entry_id: 'kn-002', shard: 'toolchain', title: 'vcpkg 依赖管理要点',
    aliases: 'vcpkg; 依赖; C++',
    summary: 'vcpkg search 先查包名，manifest 模式+vcpkg.json 锁版本。',
    body: 'vcpkg search <关键词> 查证包名与版本；manifest 模式（vcpkg.json）+ baseline 锁定。\ntriplet x64-windows 为默认；自定义 overlay 端口放 ports/ 目录。' },
  { id: 3, entry_id: 'kn-003', shard: 'general', title: 'fmtTokens 单位换算契约',
    aliases: 'K/M/B; 单位; token',
    summary: '<1000 原样；K=÷1e3、M=÷1e6、B=÷1e9；一位小数去尾零。',
    body: '全站唯一入口 fmtTokens：1234→1.2K、195472740→195.5M。\n任何新增数字展示禁止私拼格式化函数。' },
  { id: 4, entry_id: 'kn-004', shard: 'zcode', title: '子代理派发上下文包',
    aliases: 'scout; 上下文包; 锚点',
    summary: '接口签名+行号锚点落盘计划文件，coder 凭锚点窄窗口读。',
    body: '主代理零源读：>50 行源码禁直接 Read。\nscout 产出「接口签名+行号锚点」；coder 按 offset/limit 窄读，单次 ≤300 行。' },
  { id: 5, entry_id: 'kn-005', shard: 'cpp', title: 'RAII 与智能指针选型',
    aliases: 'RAII; unique_ptr; 资源管理',
    summary: '栈优先；所有权唯一用 unique_ptr，共享才 shared_ptr；禁裸 new/delete。',
    body: '资源确定性释放：析构函数承担释放职责。\nstring_view/span 零拷贝传参；optional 表可缺失；variant 替联合体。' },
  { id: 6, entry_id: 'kn-006', shard: 'windows', title: 'Windows 控制台编码链',
    aliases: 'GBK; UTF-8; chcp',
    summary: 'stdout 继承系统码页；PYTHONUTF8=1 / /utf-8 / BOM 三板斧。',
    body: '中文乱码先字节级 dump 定位环节。\nPython：PYTHONUTF8=1；MSVC：/utf-8；PowerShell 5.1：UTF-8 带 BOM。' }
];

// 环境速查样例（形状对齐 /api/env 实现：id/handle/entry_id/tags/title/summary/
// hit_count/last_hit；body 恒内联供展开渲染——与 KNOWLEDGE mock 同策略，真实
// 端点 full=1 才附 body）。排序 hit_count 降序由服务端保证，mock 预排序一致。
var ENV = [
  { id: 1, handle: 'remote-vm', entry_id: 'env-001', tags: 'host,vm',
    title: '远程测试机（示例：LAN Windows VM）',
    summary: '示例：目标机常驻 agent 端口，HTTP 直连跑命令/传文件；只能出站时走反连模式。',
    hit_count: 31, last_hit: '2026-11-17',
    body: '# remote-vm\n\n- 直连：目标机常驻 agent 端口，HTTP 驱动（跑命令/传文件/自动化矩阵）\n- 反连：目标机只出不入时走反连模式\n- 替代 RDP：不占界面不抢鼠标，可脚本化批量' },
  { id: 2, handle: 'proxy', entry_id: 'env-002', tags: 'network',
    title: '本地代理出口（示例）',
    summary: '示例：本地 HTTP 代理供外网依赖使用；localhost 联调先 --noproxy 绕开。',
    hit_count: 24, last_hit: '2026-11-16',
    body: '# proxy\n\n- export https_proxy=http://127.0.0.1:7890\n- 本地联调被劫持：curl --noproxy 或 ProxyHandler({}) 先绕代理\n- 代理不通先查代理客户端进程' },
  { id: 3, handle: 'win-dev', entry_id: 'env-003', tags: 'host,windows',
    title: 'Windows 开发机（Git Bash / MSYS）',
    summary: '示例：开发环境 Git Bash MSYS；构建走 scripts/build.cmd。',
    hit_count: 18, last_hit: '2026-11-15',
    body: '# win-dev\n\n- shell：Git Bash（MSYS）；路径含空格加引号\n- MSVC 编译一律加 /utf-8；源文件 UTF-8 无 BOM\n- 构建产物 dist/（gitignore 仅暂存）' },
  { id: 4, handle: 'mac-dev', entry_id: 'env-004', tags: 'host,macos',
    title: 'macOS 开发机（示例）',
    summary: 'bash/zsh；BSD sed -i 需空串后缀，find/xargs 行为先查证再用。',
    hit_count: 7, last_hit: '2026-11-10',
    body: '# mac-dev\n\n- BSD sed -i 与 GNU 行为差异先查证（-i 需空串后缀）\n- 多机同步走 changelog 载体 + zb rebuild' }
];

// ============================================================
// 候选样例（形状对齐 /api/candidates 实现：kind/title/summary/shard 四字段
// 已由列表行真下发——title/summary/shard 自 knowledge draft 平铺，lesson 候选
// 恒空串；kind=知识入库通道 T3 契约：lesson=聚类候选（缺省回退值），
// knowledge=人工提交通道候选，行内另带详情态 draft 的 aliases/body 供展开渲染）
// ============================================================
var CANDIDATES = [
  { id: 12, kind: 'lesson', signature: 'not-read-yet: Edit tool target file', status: 'candidate',
    created: '2026-09-10T09:12:00Z', representative: 'Edit 报 String to replace not found：目标文件未在会话内 Read',
    count: 17, suggested_shard: 'zcode', sessions_count: 24 },
  { id: 13, kind: 'lesson', signature: 'network_error: tls handshake timeout', status: 'candidate',
    created: '2026-09-10T14:41:00Z', representative: '模型 API 偶发 tls handshake timeout，重试即恢复',
    count: 6, suggested_shard: 'toolchain', sessions_count: 4 },
  { id: 14, kind: 'lesson', signature: 'off-peak-ticket-expired', status: 'candidate',
    created: '2026-09-11T08:03:00Z', representative: 'off-peak 供应商票证过期，连锁失败率上升',
    count: 3, suggested_shard: 'zcode', sessions_count: 2 },
  // knowledge 候选样例：手工提交的知识方案（正文过校验器：≥200 字+## 小节+
  // 代码围栏，mock 下可走通「采纳编辑后入库」全流程）
  { id: 15, kind: 'knowledge', signature: 'know: Go 386 平台 64 位原子字段对齐', status: 'candidate',
    created: '2026-09-18T10:05:00Z', representative: 'Go 386 平台 64 位原子操作字段必须 8 字节对齐',
    count: 1, suggested_shard: '语言与框架生态', sessions_count: 0,
    title: 'Go 386 平台 64 位原子字段对齐', shard: '语言与框架生态',
    aliases: 'go-386, atomic, unaligned, 原子对齐',
    summary: 'Go 386 目标下 64 位原子操作字段必须 8 字节对齐：结构体首位或 align64 包装。',
    body: '## 适用条件\nGOARCH=386 目标平台；结构体含 int64/uint64 原子字段（atomic.AddInt64 等）。\n\n## 验证环境与证据\n示例构建管线，2026-09，Go 1.22，Docker i386 容器复现：\n```\ngo test ./cmd/demo\n# panic: unaligned 64-bit atomic operation\n```\n\n## 结论 / 步骤\n1. 64 位原子字段放结构体首位；\n2. 或用 align64 包装类型显式保证对齐；\n3. CI 纳入 go vet 的 atomicalign 静态检查。\n\n## 坑与修复\n- 现象：仅 386 平台运行时 panic unaligned 64-bit atomic operation；根因：386 下 64 位字段仅保证 4 字节对齐；正确模式：字段置首+vet 门禁，禁靠字段顺序运气布局。' },
  // v15 行级已忽略样例：status=dismissed（GET /api/candidates?status=dismissed 的
  // 「已忽略候选」段数据源；徽标/待审列表的 status==='candidate' 过滤天然不受影响）
  { id: 16, kind: 'lesson', signature: 'httpapi: write body after eof', status: 'dismissed',
    created: '2026-09-16T15:30:00Z', representative: '写响应体时对端已断开，supercalculations 误报为候选',
    count: 4, suggested_shard: 'toolchain', sessions_count: 2,
    title: '写响应体时对端已断开', shard: 'toolchain',
    summary: 'HTTP 处理器写响应体时对端已断开（write body after eof），网关探活类请求误入候选。' }
];
var CAND_SESSIONS = {
  12: ['sess-a1f3', 'sess-b7c2', 'sess-d9e4'],
  13: ['sess-c3d1', 'sess-e5f8'],
  14: ['sess-f0a6']
};
// 候选 12 会话扩到 24 条（>20：mock 下候选详情 pill 行分页可预览）
for (var csi = 0; csi < 21; csi++) {
  CAND_SESSIONS[12].push('sess-gen-' + (csi < 9 ? '0' : '') + (csi + 1));
}

// ============================================================
// T3 忽略白名单样例（形状对齐 /api/candidates/ignored：candidates=该签名当前
// 待审行数（取消忽略后回审条数）、id=unignore 反查锚点（同签名最小 id 行）。
// 初始一条：候选 14 的签名已被忽略——GET /api/candidates 列表即预览读侧过滤
// （14 不在待审列表、13 在），POST ignore 动态追加、unignore 删除。
// ============================================================
var IGNORED = [
  { signature: 'off-peak-ticket-expired', created: '2026-09-15T11:20:00Z',
    note: '候选 #14（candidate）', candidates: 1, id: 14 }
];
function ignoredSigSet() {
  var s = {};
  IGNORED.forEach(function (ig) { s[ig.signature] = true; });
  return s;
}

// ============================================================
// 用量生成（days/models/totals/top_sessions 自洽：models=按模型份额分配日总量）
// ============================================================
var MODELS = [
  { model: 'GLM-5.3', share: .57, sessionsBase: 9 },
  { model: 'GLM-5.3-Flash', share: .18, sessionsBase: 22 },
  { model: 'GLM-5.3-Air', share: .09, sessionsBase: 4 },
  { model: 'deepseek-chat', share: .09, sessionsBase: 5 },
  { model: 'claude-sonnet-4.5', share: .06, sessionsBase: 3 },
  // 转义回归夹具：模型名含引号/尖括号必须按纯文本渲染（负例常驻，防回归）
  { model: 'evil"<b>x</b>', share: .01, sessionsBase: 1 }
];

function genUsage(days) {
  var dayList = [];
  var t = { main_in: 0, main_out: 0, sub_in: 0, sub_out: 0, cache_read: 0, cache_write: 0, reasoning: 0 };
  var sessions = 0;
  for (var i = days - 1; i >= 0; i--) {
    var weekend = new Date(dateOf(-i) + 'T00:00:00').getDay();
    var wk = (weekend === 0 || weekend === 6) ? .35 : 1;         // 周末低负载
    var burst = rnd() < .12 ? ri(15, 30) / 10 : 1;               // 偶发尖峰日
    // 口径对齐 API（终审 P1）：in 已含 cache_read——先生成缓存读与真实增量，
    // 再拼 main_in/sub_in（保证 main_in+sub_in >= cache_read，块图拆段不为负）。
    var cacheR = Math.round(ri(30, 55) * 1e5 * wk * burst);
    var cacheMain = Math.round(cacheR * .75);
    var d = {
      date: dateOf(-i),
      main_in: Math.round(ri(22, 38) * 1e5 * wk * burst) + cacheMain,
      main_out: Math.round(ri(5, 9) * 1e5 * wk * burst),
      sub_in: Math.round(ri(8, 16) * 1e5 * wk * burst) + (cacheR - cacheMain),
      sub_out: Math.round(ri(2, 4) * 1e5 * wk * burst),
      cache_read: cacheR,
      cache_write: Math.round(ri(4, 8) * 1e5 * wk * burst),
      reasoning: Math.round(ri(3, 6) * 1e5 * wk * burst),
      phantom: rnd() < .1 ? ri(1, 3) : 0
    };
    // v3 日×模型矩阵（v4.1 扩三段 days[].models[].{model,in,out,cache_read}
    // ——按日分段与按模型三段堆叠（v12）共用数据源，字段名即前后端契约）：每日 2-4 个模型真分布，
    // Σin 恒等于当日 main_in+sub_in、Σout 恒等于 main_out+sub_out（正交
    // 不变量——末段吃余量消舍入误差）；cache_read 按份额分配并钳 ≤ 各行
    // in（快照口径允许 cache>in，前端拆段再钳）。每 7 天一个 pureCache
    // 边界日：首个模型当日输入全部是缓存读（in==cache_read，新输入段高
    // 为 0 不塌柱）。
    var pool = MODELS.slice(), picked = [];
    var pickN = ri(2, 4);
    while (picked.length < pickN && pool.length) picked.push(pool.splice(ri(0, pool.length - 1), 1)[0]);
    var dayIn = d.main_in + d.sub_in, left = dayIn;
    var dayOut = d.main_out + d.sub_out, leftOut = dayOut;
    var pureCache = i % 7 === 3;
    d.models = [];
    picked.forEach(function (m, idx) {
      var last = idx === picked.length - 1;
      var v = last ? left
        : Math.min(left, Math.round(dayIn * m.share * (0.8 + rnd() * 0.4)));
      v = Math.max(v, 0);
      if (pureCache && idx === 0) v = Math.min(Math.round(d.cache_read * m.share), left);
      left -= v;
      var ov = last ? leftOut
        : Math.min(leftOut, Math.round(dayOut * m.share * (0.8 + rnd() * 0.4)));
      ov = Math.max(ov, 0);
      leftOut -= ov;
      var cv = Math.min(Math.round(d.cache_read * m.share * (0.8 + rnd() * 0.4)), v);
      cv = Math.max(cv, 0);
      if (pureCache && idx === 0) cv = v;
      if (v > 0 || ov > 0) d.models.push({ model: m.model, in: v, out: ov, cache_read: cv });
    });
    for (var k in t) t[k] += d[k];
    sessions += d.phantom > 0 ? ri(11, 16) : ri(6, 12);
    dayList.push(d);
  }
  var models = MODELS.map(function (m) {
    return {
      model: m.model,
      in: Math.round((t.main_in + t.sub_in) * m.share),
      out: Math.round((t.main_out + t.sub_out) * m.share),
      cache_read: Math.round(t.cache_read * m.share),
      cache_write: Math.round(t.cache_write * m.share),
      sessions: Math.round(sessions * m.share) + m.sessionsBase
    };
  });
  // v4.5 成本估算 cost 节（参考价口径，对齐 Go 端 computeCost：按 (日,模型)
  // 聚合一次乘 USD/M）。GLM-5.3 主力档 + Flash/Air 同档；deepseek/claude/
  // evil 未定价 → 计 0 入 unpriced_models（priced=false，不臆造价格）；
  // di===2 日 usd=0 演示零成本空态。
  var PRICES = {
    'GLM-5.3': { in: 1.4, out: 4.4, cr: 0.28 },
    'GLM-5.3-Flash': { in: 0.15, out: 0.6, cr: 0.03 },
    'GLM-5.3-Air': { in: 0.15, out: 0.6, cr: 0.03 }
  };
  var unpriced = {}, windowUsd = 0;
  // v11 ¥ 镜像契约：pricing.json CNY_RATE 同款缺省 7.2（显示层折算，
  // 单价恒 USD；usd 字段全保留向后兼容）。
  var CNY_RATE = 7.2;
  dayList.forEach(function (d, di) {
    var usd = 0;
    (d.models || []).forEach(function (m) {
      var p = PRICES[m.model];
      if (!p) { unpriced[m.model] = true; return; }
      usd += (m.in * p.in + m.out * p.out + m.cache_read * p.cr) / 1e6;
    });
    d.usd = di === 2 ? 0 : +usd.toFixed(4);
    d.cny = +(d.usd * CNY_RATE).toFixed(4);
    windowUsd += d.usd;
  });
  // v18 闲时/非闲时双面板 mock（口径镜像 API：in 已含 cache_read；面板内
  // cache_read ≤ in 保证占比 ≤100%；non_off_peak=totals−off_peak 逐字段差，
  // 全量请求数无快照源、取常量演示差集）。
  var inT = t.main_in + t.sub_in, outT = t.main_out + t.sub_out;
  var opIn = Math.round(inT * .16), opOut = Math.round(outT * .12);
  var opCR = Math.min(Math.round(t.cache_read * .15), opIn);
  var opReq = 96, opSess = 7;
  return {
    cost: {
      currency: 'CNY', // v14 契约镜像（B 侧新增字段；mock 恒 CNY 供「估算基准」小注联调）
      window_usd: +windowUsd.toFixed(4),
      window_cny: +(windowUsd * CNY_RATE).toFixed(4),
      cny_rate: CNY_RATE,
      days: dayList.map(function (d) { return { date: d.date, usd: d.usd, cny: d.cny }; }),
      priced: false,
      unpriced_models: Object.keys(unpriced).sort()
    },
    days: dayList,
    models: models,
    totals: {
      main_in: t.main_in, main_out: t.main_out, sub_in: t.sub_in, sub_out: t.sub_out,
      cache_read: t.cache_read, cache_write: t.cache_write, reasoning: t.reasoning,
      sessions: sessions, phantom_sessions: dayList.reduce(function (a, d) { return a + (d.phantom ? 1 : 0); }, 0),
      days: days
    },
    off_peak: { in: opIn, out: opOut, cache_read: opCR, requests: opReq, sessions: opSess, tasks: 5 },
    non_off_peak: {
      in: inT - opIn, out: outT - opOut, cache_read: t.cache_read - opCR,
      requests: 1180 - opReq, sessions: sessions - opSess
    },
    top_sessions: [
      { session_id: 'sess-a1f3', title: 'zb WebUI v2 重构', agent_kind: 'main', model: 'GLM-5.3',
        tokens: { in: 86700000, out: 2100000, cache_read: 81000000, cache_write: 4300000, reasoning: 860000, peak: 967000, non_cache: 5700000 },
        requests: 412,
        anomalies: [{ type: 'ctx_over_discipline', count: 38 }, { type: 'ctx_near_hardlimit', count: 2 }, { type: 'tool_errors', count: 12 }] },
      { session_id: 'sess-b7c2', title: 'T1a analyze 采集扩展', agent_kind: 'main', model: 'GLM-5.3',
        tokens: { in: 26300000, out: 940000, cache_read: 24100000, cache_write: 1900000, reasoning: 410000, peak: 549000, non_cache: 2200000 },
        requests: 187,
        anomalies: [{ type: 'ctx_over_discipline', count: 9 }, { type: 'high_retry', count: 3 }] },
      { session_id: 'sess-c3d1', title: 'scout: usage 数据层探针', agent_kind: 'subagent', model: 'GLM-5.3-Flash',
        tokens: { in: 4100000, out: 380000, cache_read: 3600000, cache_write: 420000, reasoning: 96000, peak: 184000, non_cache: 500000 },
        requests: 66, anomalies: [] },
      { session_id: 'sess-d9e4', title: 'tester: httpapi 矩阵', agent_kind: 'subagent', model: 'GLM-5.3-Flash',
        tokens: { in: 2900000, out: 260000, cache_read: 2400000, cache_write: 310000, reasoning: 71000, peak: 152000, non_cache: 500000 },
        requests: 48,
        anomalies: [{ type: 'tool_errors', count: 5 }] },
      { session_id: 'sess-e5f8', title: 'deepseek 交叉评审', agent_kind: 'main', model: 'deepseek-chat',
        tokens: { in: 9800000, out: 1200000, cache_read: 8200000, cache_write: 1300000, reasoning: 0, peak: 421000, non_cache: 1600000 },
        requests: 95,
        anomalies: [{ type: 'tool_errors', count: 4 }] }
    ]
  };
}
var USAGE_CACHE = {}; // days → data（确定性序列但避免两次拉取间数值漂移）

// ============================================================
// 会话列表 + 异常详情（/api/sessions/{id}/anomalies 契约样例）
// ============================================================
var SESSION_DAYS = {};
// 会话工作目录（v3 P4 列表行字段；按 session_id 派生，-d2 派生会话回退默认）
var SESSION_DIRS = {
  'sess-a1f3': 'F:/code/proj', 'sess-b7c2': 'F:/code/proj',
  'sess-c3d1': 'F:/code/proj-b', 'sess-d9e4': 'F:/code/proj',
  'sess-e5f8': 'D:/work/cross-review', 'sess-g1h2': 'F:/code/proj'
};
function withDirectory(rows) {
  return rows.map(function (s) {
    return Object.assign({}, s, { directory: SESSION_DIRS[s.session_id] || 'F:/code/proj' });
  });
}
SESSION_DAYS[dateOf(-1)] = withDirectory(genUsage(1).top_sessions.concat([
  { session_id: 'sess-g1h2', title: 'reviewer: 契约 v2 评审', agent_kind: 'subagent', model: 'GLM-5.3-Flash',
    tokens: { in: 1900000, out: 210000, cache_read: 1500000, cache_write: 260000, reasoning: 54000, peak: 121000, non_cache: 400000 },
    requests: 31, anomalies: [] }
]));
SESSION_DAYS[dateOf(-2)] = withDirectory(genUsage(1).top_sessions.slice(0, 3).map(function (s, i) {
  return Object.assign({}, s, { session_id: s.session_id + '-d2' + i });
}));

// 异常趋势（/api/errors/trend：days=7|30|0，0=全部）：固定日期序列
// 2026-08-14..09-12（30 天，覆盖 app.js ZB.TREND_EVENTS 五个事件节点——
// mock 用绝对日期而非 dateOf 相对偏移，保证 markLine 事件线在预览中可见）。
// 形状对齐 API 契约：窗口全日历填充，含零错误日/事件日高峰/周末低请求；
// 确定性公式生成（无 PRNG 依赖，刷新不变）。率字段与后端同式派生
// （error_rate=errors/requests、heal_rate=healed/errors，分母 0 时为 0）。
var ERR_TREND_CACHE = null;
function errTrendRows(daysWanted) {
  if (!ERR_TREND_CACHE) {
    var PEAKS = { '2026-08-23': 24, '2026-08-29': 18, '2026-09-10': 28, '2026-09-11': 16, '2026-09-12': 21 };
    var start = new Date('2026-08-14T00:00:00');
    ERR_TREND_CACHE = [];
    for (var i = 0; i < 30; i++) {
      var d = new Date(start.getTime() + i * 86400e3);
      var iso = d.getFullYear() + '-' + pad2(d.getMonth() + 1) + '-' + pad2(d.getDate());
      var wk = (d.getDay() === 0 || d.getDay() === 6) ? .45 : 1; // 周末低负载
      var errors = (i === 6 || i === 20) ? 0 : (PEAKS[iso] !== undefined ? PEAKS[iso] : 2 + (i * 7) % 7);
      var requests = Math.round((320 + (i * 53) % 240) * wk) + (PEAKS[iso] !== undefined ? 180 : 0);
      var healed = errors ? Math.round(errors * (.28 + (i % 5) * .09)) : 0;
      ERR_TREND_CACHE.push({
        date: iso, errors: errors, healed: healed, requests: requests,
        error_rate: requests ? +(errors / requests).toFixed(4) : 0,
        heal_rate: errors ? +(healed / errors).toFixed(4) : 0
      });
    }
  }
  return daysWanted === 7 ? ERR_TREND_CACHE.slice(-7) : ERR_TREND_CACHE;
}

// 全库错误统计（/api/errors/summary：tool_usage 主源十类聚合，count 降序，
// last_seen=epoch 毫秒；相对当前时间偏移保持"近 1~3 天内有错误"的观感）
var ERRORS_SUMMARY = {
  categories: [
    { category: 'not-read-yet', count: 38, last_seen: Date.now() - 2 * 3600e3 },
    { category: 'old-string-not-found', count: 21, last_seen: Date.now() - 5 * 3600e3 },
    { category: 'modified-since-read', count: 12, last_seen: Date.now() - 9 * 3600e3 },
    { category: 'quota-limit', count: 9, last_seen: Date.now() - 26 * 3600e3 },
    { category: 'bash-cancelled', count: 7, last_seen: Date.now() - 30 * 3600e3 },
    { category: 'network-tls', count: 5, last_seen: Date.now() - 52 * 3600e3 },
    { category: 'other', count: 3, last_seen: Date.now() - 70 * 3600e3 }
  ]
};

// 性能趋势（/api/perf/trend：days∈{7,30,0}，0=全部；v4.5 性能面板）：
// p50<p90 恒单调（p90≈p50×3.2-4.1）、ttft_p50 恒 < p50、cache_rate 落
// 0.90-0.99（高缓存命中观感）；i===11 日零样本——分位/命中率全 null
// （契约空态：数值 0 会冒充真实观测）。确定性公式生成（刷新不变）。
var PERF_TREND_CACHE = null;
function perfTrendRows(daysWanted) {
  if (!PERF_TREND_CACHE) {
    PERF_TREND_CACHE = [];
    for (var i = 0; i < 30; i++) {
      var iso = dateOf(-(29 - i));
      var wk = [0, 6].indexOf(new Date(iso + 'T00:00:00').getDay()) >= 0 ? .5 : 1;
      var p50 = Math.round((7800 + (i * 421) % 2900) * wk);
      var p90 = Math.round(p50 * (3.2 + (i % 9) / 10));
      PERF_TREND_CACHE.push(i === 11 ? {
        date: iso, p50: null, p90: null, ttft_p50: null, cache_rate: null, samples: 0
      } : {
        date: iso, p50: p50, p90: p90,
        ttft_p50: Math.round(p50 * .22),
        cache_rate: +(0.9 + ((i * 7) % 10) / 100).toFixed(2),
        samples: Math.round((220 + (i * 37) % 680) * wk)
      });
    }
  }
  return daysWanted === 7 ? PERF_TREND_CACHE.slice(-7) : PERF_TREND_CACHE;
}

// 按项目消耗（/api/dirs：窗口目录聚合 top10 按 in 降序，v4.5）：5 条样例
// 含长尾段截断（legacy-monorepo-migration 25 字符 >18 → 头8…尾9）与尾
// 分隔符边界（D:/work/ 回退原串）；total_in 含全部目录。
var DIRS_MOCK = {
  dirs: [
    { dir: 'F:/code/proj', short: 'proj', in: 145200000, out: 3100000, requests: 8212, sessions: 148 },
    { dir: 'F:/code/proj-b', short: 'proj-b', in: 38600000, out: 640000, requests: 1873, sessions: 42 },
    { dir: 'D:/work/legacy-monorepo-migration', short: 'legacy-m…migration', in: 12100000, out: 980000, requests: 952, sessions: 21 },
    { dir: 'F:/other/proj', short: 'proj', in: 4100000, out: 380000, requests: 466, sessions: 12 },
    { dir: 'D:/work/', short: 'D:/work/', in: 1900000, out: 210000, requests: 231, sessions: 6 }
  ],
  total_in: 201900000
};

// 围栏拦截（/api/guard/hits?days=7|30，B1 观测闭环）：guard-hits.jsonl
// 聚合样例。recent 是原始 JSON 行字符串（后端契约原文返回，前端 parse
// 取字段）；ts 相对当前时间保持「近两天有拦截」观感；by_rule/by_day 从
// 同一 rows 派生保证自洽（Σcount=total）。mock 不做窗口过滤（样例全在
// 近 7 天内，7/30 档同形状）。
function isoAgoH(hours) { return new Date(Date.now() - hours * 3600e3).toISOString(); }
var GUARD_TPL = [
  { rule: 'R-write', action: 'allow', paths: ['E:/.zcode_tool/'], project: 'F:/code/proj', cmd: 'cp dist/zb.exe E:/.zcode_tool/zb.exe' },
  { rule: 'R-write', action: 'ask', paths: ['C:/Users/user/notes.txt'], project: 'F:/code/proj', cmd: 'echo hi > C:/Users/user/notes.txt' },
  { rule: 'H-003', action: 'hint', paths: [], project: 'F:/code/proj', cmd: 'python load.py\nUnicodeDecodeError: gbk codec...' },
  { rule: 'R-del', action: 'ask', paths: ['E:/old-backup.zip'], project: 'F:/code/proj', cmd: 'rm E:/old-backup.zip' },
  { rule: 'R-sed', action: 'deny', paths: [], project: 'F:/code/proj', cmd: "sed -i 's/a/b/' internal/httpapi/ops.go" },
  { rule: 'H-001', action: 'hint', paths: [], project: 'F:/code/proj', cmd: 'Error: no such column: e.name (SQLite)' },
  { rule: 'R-del', action: 'ask', paths: ['C:/Users/user/.zcode/cli/config.json'], project: 'F:/code/proj', cmd: 'del "C:\\Users\\user\\.zcode\\cli\\config.json"' },
  { rule: 'R-taskkill', action: 'deny', paths: [], project: 'F:/code/proj-b', cmd: 'taskkill //IM node.exe //F' },
  { rule: 'R-del', action: 'ask', paths: ['E:/logs/old'], project: 'F:/code/proj', cmd: 'rm -rf E:/logs/old' },
  { rule: 'R-write', action: 'ask', paths: ['D:/work/draft.md'], project: 'F:/code/proj', cmd: 'cp notes.md D:/work/draft.md' }
];
// 循环生成 25 条（>20 条：每页 20 装不满，mock 下翻页可预览）；模板循环
// 覆盖全部 action 色档与转义形态（反斜杠路径、多行命令）；ts 随序递增。
var GUARD_ROWS = [];
for (var gi = 0; gi < 25; gi++) {
  var gt = GUARD_TPL[gi % GUARD_TPL.length];
  GUARD_ROWS.push({ ts: isoAgoH(gi + 1), rule: gt.rule, action: gt.action,
    paths: gt.paths.slice(), project: gt.project, cmd: gt.cmd });
}
function guardHitsMock(daysWanted) {
  var rules = {}, byDay = {};
  GUARD_ROWS.forEach(function (h) {
    rules[h.rule] = (rules[h.rule] || 0) + 1;
    var d = h.ts.slice(0, 10);
    byDay[d] = (byDay[d] || 0) + 1;
  });
  var byRule = Object.keys(rules).map(function (k) { return { rule: k, count: rules[k] }; })
    .sort(function (a, b) { return b.count - a.count || (a.rule < b.rule ? -1 : 1); });
  var dayList = Object.keys(byDay).sort().map(function (k) { return { date: k, count: byDay[k] }; });
  // probe_excluded 契约同步后端（样例无探针行故恒 0；后端为全文件口径
  // 不受 days 窗口限制）。
  return {
    days: daysWanted, total: GUARD_ROWS.length, probe_excluded: 0,
    by_rule: byRule, by_day: dayList,
    recent: GUARD_ROWS.map(function (h) { return JSON.stringify(h); })
  };
}

// 围栏规则管理（/api/guard/rules，B2「围栏」区下半）：内置清单文案与 Go
// 端 guard.BuiltinRules() 同源镜像；hits 从 GUARD_ROWS 派生（+hint 行）；
// POST 动作（toggle/add/remove/add_allow/remove_allow）可变更本 mock 状态
// （即时生效于下次 GET）。allow_paths 与计划初始白名单同源（目录条目尾
// 分隔符=前缀语义，粒度判定同后端 AllowDirEntry 镜像）。
var GUARD_RULES = {
  allow_paths: [
    'E:\\.zcode_tool\\',
    'C:\\Users\\user\\.zcode\\',
    'C:\\Users\\user\\.agents\\'
  ],
  builtin: [
    { id: 'R-taskkill', kind: 'deny', desc: 'taskkill /IM 按镜像名通杀同名进程（#175），改 //PID 定点', enabled: true, hits: 1 },
    { id: 'R-pyc', kind: 'deny', desc: 'python -c 代码含反斜杠/换行（#147 转义吞字节），Write 落文件再执行', enabled: true, hits: 0 },
    { id: 'R-sed', kind: 'deny', desc: 'sed -i / --in-place 改源码（MSYS 历史坑），一律 Edit 工具', enabled: true, hits: 1 },
    { id: 'R-redirect-src', kind: 'deny', desc: '重定向 > 改写项目内源码文件（#180 两次事故），改用 Edit', enabled: true, hits: 0 },
    { id: 'R-gitsecret', kind: 'deny', desc: 'git add/commit 目标含密钥/凭据路径，密钥禁入库', enabled: true, hits: 0 },
    { id: 'R-del', kind: 'ask', desc: '项目外删除目标（rm/del/Remove-Item 等）需用户批准', enabled: true, hits: 3 },
    { id: 'R-write', kind: 'ask', desc: '项目外写目标（Write/Edit/重定向/cp 目标端）需用户批准', enabled: true, hits: 2 }
  ],
  user_rules: [
    { id: 'U-001', kind: 'deny', tool: 'bash', pattern: 'git\\s+push\\s+--force', reason: '强推覆盖远端历史（团队契约禁），改 git push 常规推送', lesson_id: null, enabled: true, source: 'manual', created: '2026-09-14T10:20:00+08:00', hits: 0 },
    { id: 'U-002', kind: 'ask', tool: 'any', pattern: 'rsync\\s+--delete', reason: 'rsync 删除目标端多余文件，需确认方向与目标', lesson_id: 152, enabled: true, source: 'tune', created: '2026-09-14T21:35:00+08:00', hits: 0 }
  ],
  hints: [
    { id: 'H-001', signature: 'no such column', context: 'SQL 别名错误：SELECT 列须用表别名限定（FROM entry e → e.name）。zb query --kind lesson --q "no such column" 查看正确模式。', lesson_id: 166, enabled: true, hits: 1 },
    { id: 'H-003', signature: 'UnicodeDecodeError|gbk', context: 'Windows Python 默认 GBK：环境加 PYTHONUTF8=1 重跑。zb query --kind lesson --q "PYTHONUTF8" 查看正确模式。', lesson_id: null, enabled: true, hits: 1 }
  ]
};
function guardRulesMock() {
  return JSON.parse(JSON.stringify(GUARD_RULES));
}

var ANOMALY_DETAILS = {
  'sess-a1f3': {
    session_id: 'sess-a1f3', title: 'zb WebUI v2 重构', agent_kind: 'main', model: 'GLM-5.3',
    token: {
      peak_input: 967000, peak_time: '2026-09-10 15:42:11',
      over_300k_requests: 38, over_900k_requests: 2,
      non_cache_total: 5700000,
      sum_in: 86700000, sum_out: 2100000, sum_cache_read: 81000000, sum_cache_write: 4300000,
      sum_reasoning: 860000, requests: 412, turns: 96
    },
    overflow_requests: [
      { time: '15:42:11', model: 'GLM-5.3', input: 967000, cache_read: 963000, non_cache: 4000, agent: 'main', phantom: true },
      { time: '15:51:03', model: 'GLM-5.3', input: 912000, cache_read: 909000, non_cache: 3000, agent: 'main', phantom: true },
      { time: '14:08:47', model: 'GLM-5.3', input: 645000, cache_read: 641000, non_cache: 4000, agent: 'main', phantom: true },
      { time: '11:22:19', model: 'GLM-5.3', input: 388000, cache_read: 380000, non_cache: 8000, agent: 'main' },
      { time: '10:04:56', model: 'GLM-5.3', input: 312000, cache_read: 309000, non_cache: 3000, agent: 'main' }
    ],
    errors: [
      { time: '10:31:07', tool: 'Edit', category: 'not-read-yet', message: 'String to replace not found（file: httpapi.go）', target: 'internal/httpapi/httpapi.go', status: 'recovered', healed: true, lesson_hint: '近3天新增 2 条相关教训' },
      { time: '11:47:22', tool: 'Bash', category: 'bash-cancelled', message: 'go build 超时中断后残留锁', target: 'go build ./...', status: 'recovered', healed: true },
      { time: '13:15:40', tool: 'Edit', category: 'modified-since-read', message: 'File has been modified since read（theme.css）', target: 'static/theme.css', status: 'recovered', healed: false, lesson_hint: '近3天新增 2 条相关教训' },
      { time: '15:02:18', tool: 'Read', category: 'other', message: '读取 101KB 大文件被 300 行窗口拒绝', target: 'static/app.js', status: 'ok', healed: false },
      { time: '16:20:44', tool: 'Edit', category: 'old-string-not-found', message: 'old_string 多处命中定位失败（sessions.go）', target: 'internal/httpapi/sessions.go', status: 'recovered', healed: true },
      { time: '17:05:11', tool: 'Bash', category: 'quota-limit', message: 'off-peak 票证过期连锁失败', target: 'node --check app.js', status: 'recovered', healed: false, lesson_hint: '近3天新增 1 条相关教训' },
      { time: '17:42:03', tool: 'WebFetch', category: 'network-tls', message: 'TLS 连接被远端重置（docs 站）', target: 'https://example.com/docs', status: 'ok', healed: true },
      { time: '18:15:29', tool: 'Edit', category: 'not-read-yet', message: '会话注入内容不等于已读（review.html）', target: 'static/review.html', status: 'recovered', healed: true },
      { time: '18:58:47', tool: 'Agent', category: 'agent-cancelled', message: '子代理 30 分钟无进展被取消', target: 'subagent: coder T3', status: 'recovered', healed: false },
      { time: '19:30:12', tool: 'Edit', category: 'input-schema', message: '参数缺少必填 file_path 字段', target: 'internal/httpapi/usage.go', status: 'ok', healed: true },
      { time: '20:11:55', tool: 'Bash', category: 'bash-cancelled', message: '长测试矩阵被用户中断', target: 'go test ./...', status: 'recovered', healed: true, lesson_hint: '近3天新增 2 条相关教训' },
      { time: '21:04:38', tool: 'Edit', category: 'modified-since-read', message: '记忆文件被自动记忆系统并发写（MEMORY.md）', target: 'memory/MEMORY.md', status: 'recovered', healed: true }
    ],
    error_summary: [
      { category: 'not-read-yet', count: 7 },
      { category: 'modified-since-read', count: 5 },
      { category: 'bash-cancelled', count: 3 },
      { category: 'other', count: 1 },
      { category: 'old-string-not-found', count: 1 },
      { category: 'quota-limit', count: 1 },
      { category: 'network-tls', count: 1 },
      { category: 'agent-cancelled', count: 1 },
      { category: 'input-schema', count: 1 }
    ]
  },
  'sess-b7c2': {
    session_id: 'sess-b7c2', title: 'T1a analyze 采集扩展', agent_kind: 'main', model: 'GLM-5.3',
    token: {
      peak_input: 549000, peak_time: '2026-09-09 17:26:44',
      over_300k_requests: 9, over_900k_requests: 0,
      non_cache_total: 2200000,
      sum_in: 26300000, sum_out: 940000, sum_cache_read: 24100000, sum_cache_write: 1900000,
      sum_reasoning: 410000, requests: 187, turns: 51
    },
    overflow_requests: [
      { time: '17:26:44', model: 'GLM-5.3', input: 549000, cache_read: 547000, non_cache: 2000, agent: 'main' },
      { time: '16:40:12', model: 'GLM-5.3', input: 421000, cache_read: 418000, non_cache: 3000, agent: 'main' },
      { time: '14:55:31', model: 'GLM-5.3', input: 335000, cache_read: 332000, non_cache: 3000, agent: 'main' }
    ],
    errors: [
      { time: '16:12:09', tool: 'Bash', category: 'network-tls', message: 'proxy tls handshake timeout（api 调用）', target: 'api.bigmodel.cn', status: 'recovered', healed: true, lesson_hint: '近3天新增 1 条相关教训' },
      { time: '17:31:55', tool: 'Bash', category: 'quota-limit', message: 'off-peak ticket expired', target: 'ZCODE_API_KEY', status: 'blocked', healed: false }
    ],
    error_summary: [
      { category: 'network-tls', count: 3 },
      { category: 'quota-limit', count: 2 }
    ]
  }
};

// ============================================================
// ops（运维整理任务：summary/schedule/apikey/run/reports/stats）
// ============================================================
var OPS_SUMMARY = {
  total: { in: 150000000, out: 32000000, cache_read: 98000000, cache_write: 21000000, reasoning: 13500000 },
  ops: {
    last: { date: dateOf(0), in: 820000, out: 150000, total: 970000 },
    cumulative: { runs: 14, in: 10500000, out: 1800000, total: 12300000 }
  }
};

// 可变状态（POST 后更新；GET 回显——api_key 永不回显，只回 api_key_set）。
// tasks 是 M4 双任务契约：顶层 enabled/time 是 integrate 的兼容镜像
// （与 Go 端 scheduleConfigJSON 同口径）。
var SCHEDULE = { enabled: true, time: '07:30', api_key_set: false, last_run: dateOf(0) + ' 07:30:02', last_status: 'ok',
  tasks: [
    { name: 'integrate', enabled: true, time: '07:30' },
    { name: 'tune', enabled: false, time: '21:30' }
  ],
  model: 'local-glm/GLM-5.3', base_url: 'https://open.bigmodel.cn/api/anthropic',
  max_turns: 40, budget_tokens: 500000, disallowed_tools: ['AskUserQuestion'], repo_dir: '' };

var REPORTS = [
  // 手写段严格日期降序（0,0,-1,-2,-4）：镜像后端 ops.go 报告列表契约
  //（独立探针 A5 全量降序断言），生成段自 -5 起续接降序。
  { task: 'integrate', date: dateOf(0), title: '会话整理日报', file: 'reports/integrate-' + dateOf(0) + '.html', size: 48210,
    runs: [{ session: 'ops-0911-1', model: 'GLM-5.3', tokens: 970000, time: '07:30:02' }] },
  { task: 'tune', date: dateOf(0), title: '每日调优报告（agents/skills 定义）', file: 'reports/tune-' + dateOf(0) + '.html', size: 38104,
    runs: [{ session: 'ops-0911-2', model: 'GLM-5.3', tokens: 640000, time: '21:30:04' }] },
  { task: 'integrate', date: dateOf(-1), title: '会话整理日报', file: 'reports/integrate-' + dateOf(-1) + '.html', size: 51802,
    runs: [{ session: 'ops-0910-1', model: 'GLM-5.3', tokens: 1120000, time: '07:30:03' }] },
  { task: 'integrate', date: dateOf(-2), title: '会话整理日报（含 zb 自身改动评审）', file: 'reports/' + dateOf(-2) + '.html', size: 66407,
    runs: [
      { session: 'ops-0909-1', model: 'GLM-5.3', tokens: 1430000, time: '10:00:05' },
      { session: 'ops-0909-2', model: 'GLM-5.3-Flash', tokens: 310000, time: '10:41:20' }
    ] },
  { task: 'tune', date: dateOf(-4), title: '每日调优报告（旧版无建议清单）', file: 'reports/tune-' + dateOf(-4) + '.html', size: 30522,
    runs: [{ session: 'ops-0907-1', model: 'GLM-5.3', tokens: 520000, time: '21:30:06' }] }
];
// 循环再生成 21 条（总 26 条 >20：mock 下报告列表翻页可预览）；日期自 -5
// 起降序、任务 integrate 为主每 3 条一条 tune（tune 详情走 reportHTML 生成，
// 无建议清单条目=旧版报告占位分支可预览）。
for (var rpi = 0; rpi < 21; rpi++) {
  var rdd = dateOf(-(5 + rpi));
  var rtt = rpi % 3 === 2 ? 'tune' : 'integrate';
  REPORTS.push({
    task: rtt, date: rdd,
    title: rtt === 'tune' ? '每日调优报告' : '会话整理日报',
    file: 'reports/' + (rtt === 'tune' ? 'tune-' : 'integrate-') + rdd + '.html',
    size: 30000 + rpi * 977,
    runs: [{ session: 'ops-' + rdd.replace(/-/g, '').slice(2) + '-1', model: 'GLM-5.3',
      tokens: 800000 + rpi * 21000, time: rtt === 'tune' ? '21:30:05' : '07:30:05' }]
  });
}

// tune 结构化建议清单（与 REPORTS 的 tune dateOf(0) 条目对齐；dateOf(-4)
// 旧 tune 报告刻意无对应条目——预览占位分支）。03/04 演示 impl 终态
//（implemented/skipped+reason，D2c 采纳即自动实现闭环）。
var TUNE_SUGGESTS = [
  { date: dateOf(0), items: [
    { id: dateOf(0) + '-01', title: 'coder 定义补「Edit 前置读」硬规则', level: '高', category: 'agents',
      evidence: 'top_errors：not-read-yet 占 38%（近 7 天 21 次）', suggestion: '在 coder.md 核心工作流第 2 条加：Edit 前必须 Read 目标窗口，报错即重读。',
      status: 'proposed', ts: dateOf(0) + ' 21:31:02' },
    { id: dateOf(0) + '-02', title: 'scout 探针输出加行数上限', level: '中', category: 'skills',
      evidence: 'by_model：scout 会话输出/输入比 0.31，高于其他代理 2 倍', suggestion: 'SKILL.md 加「回灌 ≤30 行」示例。',
      status: 'proposed', ts: dateOf(0) + ' 21:31:02' },
    { id: dateOf(0) + '-03', title: 'reviewer 评审清单加领域致命项核对', level: '中', category: 'agents',
      evidence: '近 7 天 3 条教训源于致命项未核对', suggestion: 'reviewer.md 评审输入节加致命项逐条核对要求。',
      status: 'implemented', reason: 'reviewer.md 评审输入节新增「领域致命项逐条核对」小节并随基线提交', ts: dateOf(0) + ' 22:02:11' },
    { id: dateOf(0) + '-04', title: '全局 AGENTS.md 加会话拆分阈值提醒', level: '低', category: 'global',
      evidence: 'usage：2 个会话峰值超 300K 上限', suggestion: '建议段文案见报告 HTML 第四节，可直接粘贴。',
      status: 'skipped', reason: '全局 AGENTS.md 授权只建议不自动改，文案已在报告建议段给出', ts: dateOf(0) + ' 22:02:15' },
    { id: dateOf(0) + '-05', title: 'lessons 陈旧检测：2 条引用已退役功能', level: '低', category: 'stale-lesson',
      evidence: 'lessons 全库扫描命中已退役功能关键词（挂链/guard-rule/LEDGER.md/.zcode-permit/宿主子会话）共 2 条；明细：zcode#le-014《commit 挂链提醒整改流程》 [挂链]；general#le-015《guard-rule 起草通道使用》 [guard-rule]',
      suggestion: '共 2 条 lesson 仍引用已退役功能（死条目，照做必然失败）：确认已退役可整条删除或改写去引用。',
      status: 'proposed', ts: dateOf(0) + ' 21:31:02',
      hits: [
        { shard: 'zcode', entryID: 'le-014', title: 'commit 挂链提醒整改流程（挂链提醒整支已退役）', keyword: '挂链' },
        { shard: 'general', entryID: 'le-015', title: 'guard-rule 起草通道使用说明（起草已退役）', keyword: 'guard-rule' }
      ] }
  ] }
];

function reportHTML(date, task) {
  var isTune = task === 'tune';
  var title = (isTune ? '每日调优报告' : '会话整理日报') + ' ' + date;
  var body = isTune
    ? '<h1>每日调优报告（mock 样张） · ' + date + '</h1>' +
      '<h2>统计洞察</h2><p>top_errors 集中 not-read-yet（38%）；教训重复入库环比 +12%。</p>' +
      '<h2>已应用改动清单</h2><p>coder.md 工作流第 5 条补锚点纪律（依据：top_errors）。</p>' +
      '<h2>未改动项与理由</h2><p>skills 措辞调整证据不足，仅列建议。</p>' +
      '<h2>建议段</h2><p>全局 AGENTS.md 建议文案（与结构化建议清单一一对应）。</p>'
    : '<h1>会话整理日报（mock 样张） · ' + date + '</h1>' +
      '<h2>高消耗会话 top3</h2><table><tr><th>会话</th><th>标题</th><th class="num">净输入</th><th class="num">峰值</th></tr>' +
      '<tr><td>sess-a1f3</td><td>zb WebUI v2 重构</td><td class="num">5.7M</td><td class="num">967.0K</td></tr>' +
      '<tr><td>sess-b7c2</td><td>T1a analyze 采集扩展</td><td class="num">2.2M</td><td class="num">549.0K</td></tr>' +
      '<tr><td>sess-e5f8</td><td>deepseek 交叉评审</td><td class="num">1.6M</td><td class="num">421.0K</td></tr></table>' +
      '<h2>效率结论</h2><p>主会话上下文健康（缓存命中率 93%）；Edit 类错误集中在 not-read-yet（6 次），建议入库候选 #12。</p>' +
      '<h2>优化点（已落盘 pending/）</h2><p>1. usage 页趋势图 Y 轴刻度自适应；2. lessons 浏览模式分页。</p>';
  return '<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><title>' + title + '</title>' +
    '<style>body{font:14px/1.8 system-ui,"Microsoft YaHei";color:#0f2540;background:#f8fafd;margin:0;padding:24px}' +
    'h1{font-size:18px}h2{font-size:15px;margin-top:22px;border-left:3px solid #0891b2;padding-left:8px}' +
    'table{border-collapse:collapse;width:100%}td,th{border:1px solid #dbe4f0;padding:6px 10px;text-align:left}' +
    '.num{font-family:ui-monospace,Consolas,monospace}</style></head><body>' + body + '</body></html>';
}

// v9 合并表行新增字段：directory/models/first_date/last_date/last_ts
// （last_ts=该日本地毫秒时间戳，排序键）；v15 增 first_ts（窗口内首条请求
// 毫秒时刻，日期列开始时间小字数据源）。sess-b7c2 是跨日合并样本
// （3 天 3 模型，演示日期范围副显与「+N」模型截断）。
function tsOf(dayOffset, hm) { return new Date(dateOf(dayOffset) + 'T' + hm).getTime(); }
var OPS_STATS = {
  // v10：session 视图全库口径（后端 window 字段镜像："full"=全库起点
  // 正常；"fallback:30d"=起点查询失败回退近 30 天——mock 恒演示全库态）。
  session: { scope: 'session', window: 'full', rows: [
    { key: 'sess-a1f3', label: 'zb WebUI v2 重构', sessions: 1, requests: 412, in: 86700000, out: 2100000, cache_read: 81000000, total: 89660000, errors: 13, error_rate: .032,
      directory: SESSION_DIRS['sess-a1f3'], models: ['GLM-5.3'], first_date: dateOf(-1), last_date: dateOf(-1), first_ts: tsOf(-1, '09:15'), last_ts: tsOf(-1, '21:40'),
      notes: [{ type: 'problem', text: '38 次请求上下文超 300K 上限，2 次接近 1M 模型上限' }, { type: 'win', text: '缓存命中率 93.4%，净输入仅 5.7M' }] },
    { key: 'sess-b7c2', label: 'T1a analyze 采集扩展', sessions: 3, requests: 187, in: 26300000, out: 940000, cache_read: 24100000, total: 27650000, errors: 5, error_rate: .027,
      directory: SESSION_DIRS['sess-b7c2'], models: ['GLM-5.3', 'GLM-5.3-Flash', 'deepseek-chat'], first_date: dateOf(-3), last_date: dateOf(-1), first_ts: tsOf(-3, '10:30'), last_ts: tsOf(-1, '18:05'),
      notes: [{ type: 'problem', text: 'off-peak 票证过期阻塞 2 次' }] },
    { key: 'sess-c3d1', label: 'scout: usage 数据层探针', sessions: 1, requests: 66, in: 4100000, out: 380000, cache_read: 3600000, total: 4576000, errors: 0, error_rate: 0,
      directory: SESSION_DIRS['sess-c3d1'], models: ['GLM-5.3-Flash'], first_date: dateOf(-1), last_date: dateOf(-1), last_ts: tsOf(-1, '16:20'),
      notes: [{ type: 'win', text: '零错误轻量任务' }] },
    { key: 'sess-e5f8', label: 'deepseek 交叉评审', sessions: 1, requests: 95, in: 9800000, out: 1200000, cache_read: 8200000, total: 11000000, errors: 4, error_rate: .042,
      directory: SESSION_DIRS['sess-e5f8'], models: ['deepseek-chat'], first_date: dateOf(-2), last_date: dateOf(-2), last_ts: tsOf(-2, '22:10'),
      notes: [{ type: 'problem', text: '网络 tls 超时 4 次，建议本地代理直连' }] },
    { key: 'sess-g1h2', label: 'reviewer: 契约 v2 评审', sessions: 2, requests: 31, in: 1900000, out: 210000, cache_read: 1500000, total: 2164000, errors: 0, error_rate: 0,
      directory: SESSION_DIRS['sess-g1h2'], models: ['GLM-5.3-Flash'], first_date: dateOf(-2), last_date: dateOf(-1), last_ts: tsOf(-1, '09:15'), notes: [] }
  ] },
  day: { scope: 'day', rows: [0, 1, 2, 3, 4, 5, 6].map(function (i) {
    return {
      key: dateOf(-i), label: dateOf(-i), sessions: ri(6, 14), requests: ri(60, 420),
      in: ri(18, 66) * 1e5, out: ri(4, 12) * 1e5, cache_read: ri(16, 50) * 1e5,
      errors: ri(0, 9), error_rate: ri(0, 45) / 1000,
      // v9 行形状镜像：day 行新字段零值（models 恒数组——Go writeStatsScope
      // 单点补空片，mock 同步禁 null）
      directory: '', models: [], first_date: '', last_date: '', last_ts: 0,
      notes: i === 0 ? [{ type: 'win', text: 'Edit 错误环比下降 40%' }] : (i === 2 ? [{ type: 'problem', text: '尖峰日：单会话峰值 967K' }] : [])
    };
  }) },
  all: { scope: 'all', rows: [
    { key: 'all', label: '全部会话（全时段）', sessions: 348, requests: 25271, in: 150000000, out: 32000000, cache_read: 98000000, total: 195500000, errors: 104, error_rate: .004,
      directory: '', models: [], first_date: '', last_date: '', last_ts: 0,
      notes: [
        { type: 'win', text: '缓存命中率 65.3%，上下文复用健康' },
        { type: 'problem', text: '3427 行请求 >300K（其中 92.8% 为缓存命中，净输入 ≤2048）' },
        { type: 'problem', text: 'not-read-yet 类错误占比 38%，优先治理' }
      ] }
  ] }
};

// ============================================================
// M3 耗时明细（/api/sessions/{id}/turns[/turnId]、/api/perf/sessions、
// /api/perf/tools）：确定性生成+进程内缓存（列表与下钻共用同一份数据，
// PRNG 消费一次定型，刷新不变）。字段形状镜像 latency.go 的 turnJSON/
// modelJSON/toolJSON；抽样保留 null 字段形态，供前端 — 空值分支预览。
// ============================================================
var TURN_STATUSES = ['completed', 'completed', 'completed', 'error', 'cancelled'];
var TURNS_CACHE = {};
function turnsFor(sid) {
  if (!TURNS_CACHE[sid]) {
    var n = ri(6, 14);
    var t0 = Date.now() - ri(2, 20) * 3600e3;
    var turns = [];
    for (var i = 0; i < n; i++) {
      var st = pick(TURN_STATUSES);
      var dur = ri(4, 180) * 1000;
      var tin = ri(8, 220) * 1e4;
      turns.push({
        seq: i + 1,
        turn_id: 'turn-' + String(sid).replace(/[^a-zA-Z0-9]/g, '') + '-' + pad2(i + 1),
        status: st,
        started_at: t0 + i * ri(30, 180) * 1e3,
        duration_ms: st === 'cancelled' ? Math.round(dur * .3) : dur,
        ttft_ms: i === 2 ? null : ri(300, 4200), // 抽样一轮 null 演示「—」分支
        model_requests: ri(1, 3),
        model_duration_ms: ri(2, Math.max(3, Math.floor(dur / 1000))) * 1000,
        tool_calls: ri(0, 5),
        tool_duration_ms: ri(0, 30) * 1e3,
        tool_errors: rnd() < .15 ? 1 : 0,
        input_tokens: tin,
        output_tokens: ri(2, 40) * 1e3,
        cache_read: Math.round(tin * (.5 + rnd() * .4))
      });
    }
    TURNS_CACHE[sid] = { session_id: sid, synced_until: Date.now() - ri(1, 40) * 60000, turns: turns };
  }
  return TURNS_CACHE[sid];
}
var TURN_DETAIL_CACHE = {};
function turnDetailFor(sid, turnId) {
  var key = sid + '\n' + turnId;
  if (!TURN_DETAIL_CACHE[key]) {
    var t = null;
    turnsFor(sid).turns.forEach(function (x) { if (x.turn_id === turnId) t = x; });
    if (!t) return null;
    var models = [];
    for (var i = 0; i < t.model_requests; i++) {
      models.push({
        id: 'usage_model_main_' + sid + '_' + i, // 字符串形态镜像后端源 id（TEXT 主键）
        agent: i === 0 ? 'main' : 'subagent',
        model_id: pick(['GLM-5.3', 'GLM-5.3-Flash', 'claude-sonnet-4.5']),
        provider_id: pick(['account:bigmodel-individual-coding-plan', 'account:anthropic', 'zhipu']),
        query_source: 'agent',
        status: (t.status === 'error' && i === t.model_requests - 1) ? 'error' : 'completed',
        duration_ms: Math.max(800, Math.round(t.model_duration_ms / t.model_requests)),
        ttft_ms: t.ttft_ms,
        retry_count: rnd() < .2 ? ri(1, 2) : 0,
        input_tokens: t.input_tokens, output_tokens: t.output_tokens
      });
    }
    var TOOLS = ['Edit', 'Bash', 'Read', 'Agent', 'Write', 'WebFetch', 'Grep'];
    var tools = [];
    for (var k = 0; k < t.tool_calls; k++) {
      tools.push({
        id: k + 1,
        tool_name: pick(TOOLS),
        status: rnd() < .12 ? 'error' : 'completed',
        duration_ms: ri(200, 12000),
        ttfo_ms: ri(50, 900),
        exit_code: rnd() < .5 ? 0 : (rnd() < .5 ? null : 1),
        truncated: rnd() < .1 ? 1 : 0,
        error_type: rnd() < .12 ? pick(['not-read-yet', 'old-string-not-found', 'timeout']) : null
      });
    }
    TURN_DETAIL_CACHE[key] = { turn: t, models: models, tools: tools };
  }
  return TURN_DETAIL_CACHE[key];
}
// perf 排行：total_duration_ms 严格降序镜像后端排序契约；title/directory
// 从会话列表 mock 行取（未知回退 null），徽标两态（闲时/子代理）全覆盖。
var PERF_SESS_SPEC = [
  { sid: 'sess-a1f3', sub: false, off: false },
  { sid: 'sess-b7c2', sub: false, off: false },
  { sid: 'sess-e5f8', sub: false, off: true },
  { sid: 'sess-c3d1', sub: true, off: false },
  { sid: 'sess-d9e4', sub: true, off: false },
  { sid: 'sess-g1h2', sub: true, off: true }
];
var PERF_SESSIONS = PERF_SESS_SPEC.map(function (p, i) {
  var row = OPS_STATS.session.rows.filter(function (r) { return r.key === p.sid; })[0] || {};
  var turns = ri(12, 96);
  return {
    session_id: p.sid, title: row.label || null, directory: SESSION_DIRS[p.sid] || null,
    parent_id: p.sub ? 'sess-a1f3' : null, is_subagent: p.sub, offpeak: p.off,
    turns: turns, model_requests: turns * ri(2, 5), model_duration_ms: ri(40, 900) * 1e3,
    tool_calls: turns * ri(1, 4), tool_duration_ms: ri(5, 120) * 1e3,
    total_duration_ms: (PERF_SESS_SPEC.length - i) * 1800e3 + ri(0, 1799) * 1e3,
    ttft_sum: turns * ri(500, 3000), input_tokens: row.in || ri(2, 90) * 1e5,
    output_tokens: row.out || ri(1, 9) * 1e4, last_started_at: tsOf(-1, '21:40')
  };
});
var PERF_TOOLS = ['Edit', 'Bash', 'Read', 'Agent', 'Write', 'WebFetch', 'Grep'].map(function (name, i) {
  var count = ri(40, 900), p50 = ri(120, 4000), p90 = Math.round(p50 * (3 + (i % 4)));
  return { tool_name: name, count: count, total_ms: count * Math.round((p50 + p90) / 2),
    p50_ms: p50, p90_ms: p90, max_ms: p90 * ri(2, 4), errors: i < 3 ? ri(0, 6) : 0 };
});

// —— 请求速度（/api/usage/speed，2026-11-25 v2 按模型分线）：镜像 Go 端
// handleUsageSpeed 响应形状 {from,to,bucket_ms,sampled,models[],series[
// {model,points[{ts,v,n}],hours[{h,n,avg,max,min}]}],models_omitted}。
// 独立 seed 的局部 PRNG（不消费全局 rnd——防扰动其他懒生成 mock 的确定性
// 序列，mulberry32 可重复实例化）。近 24h 240 请求三模型轮转；速度=解码
// 口径（18~75 tok/s 平滑随机游走，相邻点相关）。1s 桶聚合（ts=秒桶起点，
// sampled=false，bucket_ms=1000）+小时聚合（本地小时截断，与 Go 端
// time.Local 截断同构）；v/avg/max/min 出口统一 round1；models 按请求
// 数降序（并列名字升序）；from/to 过滤沿袭 v1（from=0/缺=不过滤）。
var SPEED_CACHE = null;
function speedMock(from, to) {
  if (!SPEED_CACHE) {
    var srnd = mulberry32(0x5feed);
    var MODELS = ['GLM-5.3', 'GLM-5.3-Flash', 'claude-sonnet-4.5'];
    var now = Date.now(), pts = [], dec = 42;
    for (var i = 0; i < 240; i++) {
      var ts = now - Math.round((240 - i) * (24 * 36e5 / 240));
      dec = Math.max(18, Math.min(75, dec + (srnd() - 0.5) * 9));
      pts.push({ ts: ts, v: dec, model: MODELS[i % 3] });
    }
    SPEED_CACHE = pts;
  }
  // 聚合在 from/to 过滤之后（镜像后端「查询窗口内聚合」语义）；r1=round1
  // （速度口径唯一舍入出口，与 Go 端 round1 同名同义）。
  function r1(x) { return Math.round(x * 10) / 10; }
  var aggs = {};
  SPEED_CACHE.filter(function (p) {
    return (!from || p.ts >= from) && (!to || p.ts <= to);
  }).forEach(function (p) {
    var m = aggs[p.model];
    if (!m) m = aggs[p.model] = { count: 0, buckets: {}, hours: {} };
    m.count++;
    var bk = Math.floor(p.ts / 1000) * 1000; // 秒桶起点
    var b = m.buckets[bk];
    if (!b) b = m.buckets[bk] = { ts: bk, sum: 0, n: 0 };
    b.sum += p.v; b.n++;
    var hd = new Date(p.ts); hd.setMinutes(0, 0, 0); // 本地小时截断（Go 同构）
    var hk = hd.getTime();
    var h = m.hours[hk];
    if (!h) h = m.hours[hk] = { h: hk, n: 0, sum: 0, max: p.v, min: p.v };
    h.n++; h.sum += p.v;
    if (p.v > h.max) h.max = p.v;
    if (p.v < h.min) h.min = p.v;
  });
  var names = Object.keys(aggs).sort(function (a, b) {
    return aggs[b].count - aggs[a].count || (a < b ? -1 : a > b ? 1 : 0);
  });
  var series = names.map(function (name) {
    var m = aggs[name];
    var bs = Object.keys(m.buckets).map(function (k) { return m.buckets[k]; })
      .sort(function (a, b) { return a.ts - b.ts; });
    var hs = Object.keys(m.hours).map(function (k) { return m.hours[k]; })
      .sort(function (a, b) { return a.h - b.h; });
    return {
      model: name,
      points: bs.map(function (b) { return { ts: b.ts, v: r1(b.sum / b.n), n: b.n }; }),
      hours: hs.map(function (h) {
        return { h: h.h, n: h.n, avg: r1(h.sum / h.n), max: r1(h.max), min: r1(h.min) };
      })
    };
  });
  return { from: from || 0, to: to || Date.now(),
    bucket_ms: 1000, sampled: false, models: names,
    series: series, models_omitted: 0 };
}

// ============================================================
// 路由分发：serve(method, url, body) → {ok, code, data} | null（null=走真 fetch）
// ============================================================
function parseQuery(s) {
  var out = {};
  String(s || '').split('&').forEach(function (kv) {
    if (!kv) return;
    var p = kv.split('=');
    out[decodeURIComponent(p[0])] = decodeURIComponent((p[1] || '').replace(/\+/g, ' '));
  });
  return out;
}
function ok(data) { return { ok: true, code: 200, data: data }; }
// 知识入库通道辅助：自增 id（candidate/knowledge 各自独立序）+落库回形
function nextMockCandId() {
  return CANDIDATES.reduce(function (m, c) { return Math.max(m, c.id); }, 0) + 1;
}
function addMockKnowledge(kb) {
  var nid = KNOWLEDGE.reduce(function (m, k) { return Math.max(m, k.id); }, 0) + 1;
  var kn = { id: nid, entry_id: 'kn-' + ('00' + nid).slice(-3), shard: kb.shard,
    title: kb.title, aliases: kb.aliases, summary: kb.summary, body: kb.body };
  KNOWLEDGE.push(kn);
  return kn;
}

// ============================================================
// 项目台账 mock（/projects 页四端点契约，2026-11-16 REQ-001）
// 状态 slug 七态落库（todo/doing/fixing/delivered/accepted/shelved/void），
// 页面展示层映射中文；未决=todo/doing/fixing（裁决 2/11/12）。
// ============================================================
var LEDGER_MOCK = {
  projects: [
    { id: 'a1b2c3d4e5f6', root: 'F:/code/proj', orphan: false,
      reqs_open: 3, bugs_open: 0, reqs_total: 6, bugs_total: 0,
      tests_total: 12, tests_fail: 1, intakes_open: 1, gate_status: 'pass',
      last_activity: '2026-12-18T10:40:00.000000000Z' },
    // 空项目（无功能点/无缺陷）：验证它不出现在项目切换条里（REQ-019）
    { id: 'f6e5d4c3b2a1', root: 'E:/work/demo-app', orphan: false,
      reqs_open: 0, bugs_open: 0, reqs_total: 0, bugs_total: 0,
      tests_total: 0, tests_fail: 0, intakes_open: 0, gate_status: '',
      last_activity: '2026-11-15T10:22:03.000000000Z' }
  ],
  detail: {
    a1b2c3d4e5f6: {
      id: 'a1b2c3d4e5f6', root: 'F:/code/proj', created_at: '2026-09-11T09:00:00.000000000Z',
      schema_version: '1', migrated_at: '2026-11-16T21:00:00.000000000Z',
      last_backup_sha: '3f5a8c1d02e9b7a4',
      reqs: [
        { id: 'REQ-001', title: '项目台账机制——db 方案：每项目一库+hook 防忘写+备份三份+展示页', source: '用户 11-16 两轮拍板', status: 'doing', deliverable: '库/CLI/hook/页面四件套', detail: 'task/2026-11-16-zb-台账db化.md', created_at: '2026-11-16T09:00:00.000000000Z', updated_at: '2026-11-16T21:00:00.000000000Z' },
        { id: 'REQ-002', title: '用量页新增速度折线图（tok/s，逐请求一点）', source: '用户 11-16', status: 'delivered', deliverable: '页面出图+数据链路贯通', detail: 'task/2026-11-16-zb-速度折线图.md', created_at: '2026-11-16T09:10:00.000000000Z', updated_at: '2026-11-16T18:40:00.000000000Z' },
        { id: 'REQ-003', title: '统计命令行报错/重复执行频率+归因+方案', source: '用户 11-16', status: 'accepted', deliverable: '统计报告', detail: 'ledger/REQ-003-命令行报错统计与方案.md', created_at: '2026-11-16T09:20:00.000000000Z', updated_at: '2026-11-16T14:00:00.000000000Z' },
        { id: 'REQ-004', title: '命令行执行纪律内置化（deny/hint 强制）', source: '用户 11-16 拍板', status: 'todo', deliverable: '规则上线+回测误报≤1%', detail: 'task/2026-11-16-zb-执行纪律强制化.md', created_at: '2026-11-16T09:30:00.000000000Z', updated_at: '2026-11-16T09:30:00.000000000Z' }
      ],
      bugs: [
        { id: 'BUG-001', title: '宿主子会话注册表并发重写丢行', severity: 'P1', found: '2026-11-16 复验审计', status: 'delivered', detail: 'ledger/BUG-001-并发重写丢行.md', created_at: '2026-11-16T11:00:00.000000000Z', updated_at: '2026-11-16T12:00:00.000000000Z' },
        { id: 'BUG-002', title: 'create sessionId 正则兜底可被回显伪造', severity: 'P1', found: '2026-11-16 复验审计', status: 'fixing', detail: 'ledger/BUG-002-sessionId伪造面.md', created_at: '2026-11-16T11:05:00.000000000Z', updated_at: '2026-11-16T13:00:00.000000000Z' },
        { id: 'BUG-008', title: '（观察位）rename 留痕 sid 回退语义混淆', severity: 'P3', found: '2026-11-16 复验审计', status: 'shelved', detail: '见台账行（触发即升级）', created_at: '2026-11-16T11:40:00.000000000Z', updated_at: '2026-11-16T11:40:00.000000000Z' }
      ],
      tests: [
        { id: 'TC-001', req_id: 'REQ-001', title: '台账库 schema 迁移与幂等读改写', kind: 'auto', cmd: 'go test ./internal/ledger/ -run TestSchema', expect: 'rc=0', status: 'pass', last_run: '2026-11-16T21:03:00.000000000Z', last_commit: 'd054bb3abc123', created_at: '2026-11-16T09:30:00.000000000Z', updated_at: '2026-11-16T21:03:00.000000000Z' },
        { id: 'TC-002', req_id: 'REQ-002', title: '用量页速度折线图逐请求取点', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestUsageSpeed', expect: 'rc=0', status: 'fail', last_run: '2026-11-16T21:03:00.000000000Z', last_commit: 'd054bb3abc123', created_at: '2026-11-16T09:40:00.000000000Z', updated_at: '2026-11-16T21:03:00.000000000Z' },
        { id: 'TC-003', req_id: 'REQ-003', title: '命令行报错频率统计口径核对', kind: 'manual', cmd: '', expect: '报告数字与库一致', status: 'pending', last_run: '', last_commit: '', created_at: '2026-11-16T09:50:00.000000000Z', updated_at: '2026-11-16T09:50:00.000000000Z' },
        { id: 'TC-004', req_id: 'REQ-004', title: '执行纪律 deny 文案与误报回测', kind: 'auto', cmd: 'go test ./internal/guard/ -run TestDeny', expect: 'rc=0', status: 'pass', last_run: '2026-11-16T21:03:00.000000000Z', last_commit: 'd054bb3abc123', created_at: '2026-11-16T10:00:00.000000000Z', updated_at: '2026-11-16T21:03:00.000000000Z' }
      ],
      intakes: [
        { id: 3, ts: '2026-11-16T21:05:00.000000000Z', session_id: 'sess-demo', prompt: '展示层做好一些，时间、状态、分项目都清晰明了', status: 'open', req_id: '', reminded: false, updated_at: '2026-11-16T21:05:00.000000000Z' },
        { id: 2, ts: '2026-11-16T20:40:00.000000000Z', session_id: 'sess-demo', prompt: '用量页加一个速度折线图，逐请求一个点', status: 'processed', req_id: 'REQ-002', reminded: true, updated_at: '2026-11-16T20:45:00.000000000Z' },
        { id: 1, ts: '2026-11-16T20:10:00.000000000Z', session_id: 'sess-demo', prompt: '好的', status: 'dismissed', req_id: '', reminded: false, updated_at: '2026-11-16T20:10:30.000000000Z' }
      ],
      snapshots: [
        { commit_sha: 'd054bb3abc123def456', ts: '2026-11-16T21:04:15.000000000Z', counts: { reqs: 5, tests: 4, pass: 3, fail: 1, pending: 1, covered: 4 } },
        { commit_sha: '9e8d7c6b5a4321', ts: '2026-11-16T18:30:00.000000000Z', counts: { reqs: 4, tests: 3, pass: 3, fail: 0, pending: 1, covered: 3 } }
      ],
      gate: { fingerprint: 'abc123', status: 'fail', ts: '2026-11-16T21:03:00.000000000Z', commit: 'd054bb3abc123def456', pass: 3, fail: 1 },
      events: [
        { seq: 24, ts: '2026-11-16T21:04:15.123456789Z', kind: 'commit', item_id: '', session_id: 'sess-demo', source: 'hook', ref: 'd054bb3abc123', payload: '{"subject":"末段交付守卫·双门"}' },
        { seq: 23, ts: '2026-11-16T20:58:00.000000000Z', kind: 'status', item_id: 'REQ-001', session_id: 'sess-demo', source: 'cli', ref: 'REQ-001', payload: '{"from":"todo","to":"doing"}' },
        { seq: 22, ts: '2026-11-16T20:30:00.000000000Z', kind: 'note', item_id: 'BUG-002', session_id: 'sess-demo', source: 'cli', ref: 'BUG-002', payload: '{"text":"回显污染复现路径已固定"}' },
        { seq: 21, ts: '2026-11-16T20:00:00.000000000Z', kind: 'migrate', item_id: 'REQ-003', session_id: '', source: 'migrate', ref: 'REQ-003', payload: '{"table":"reqs","fields":"REQ-003 | …"}' }
      ],
      // 最新续接点（M4 端点契约：字段=checkpointJSON 全对齐；parsed=false 时
      // 结构字段缺省、raw 保留原文——降级展示形态）
      checkpoint: { seq: 25, ts: '2026-11-16T21:10:00.000000000Z', session_id: 'sess-demo',
        kind: 'manual', narrative: 'M4 Web 端点落地：最新续接点只读端点+信息卡。\nREADME/SETUP 文档三段同步完成。',
        plan_path: 'task/2026-11-16-台账续接入库设计.md', git_head: 'd054bb3abc123def', dirty: 2,
        parsed: true,
        raw: '{"v":1,"kind":"manual","narrative":"M4 Web 端点落地：最新续接点只读端点+信息卡。\\nREADME/SETUP 文档三段同步完成。","plan_path":"task/2026-11-16-台账续接入库设计.md","git_head":"d054bb3abc123def","dirty":2}' }
    },
    f6e5d4c3b2a1: {
      id: 'f6e5d4c3b2a1', root: 'E:/work/demo-app', created_at: '2026-11-15T10:00:00.000000000Z',
      schema_version: '1', migrated_at: '',
      last_backup_sha: 'aabbccddeeff0011',
      reqs: [],
      bugs: [],
      tests: [],
      intakes: [],
      snapshots: [],
      gate: null,
      events: []
    }
  }
};
LEDGER_MOCK.pending = (function () {
  var out = [];
  Object.keys(LEDGER_MOCK.detail).forEach(function (pid) {
    var d = LEDGER_MOCK.detail[pid];
    (d.bugs || []).forEach(function (b) {
      if (['todo', 'doing', 'fixing'].indexOf(b.status) >= 0) out.push({ kind: 'bug', project_id: pid, project_root: d.root, id: b.id, title: b.title, severity: b.severity, status: b.status, updated_at: b.updated_at });
    });
    (d.reqs || []).forEach(function (r) {
      if (['todo', 'doing', 'fixing'].indexOf(r.status) >= 0) out.push({ kind: 'req', project_id: pid, project_root: d.root, id: r.id, title: r.title, status: r.status, updated_at: r.updated_at });
    });
  });
  // P0→P3 再 updated_at 降序（bug 在前，req 恒排后——对齐 Go 端 pendingKey）。
  var rank = function (s) { return ['P0', 'P1', 'P2', 'P3'].indexOf(s) < 0 ? 4 : ['P0', 'P1', 'P2', 'P3'].indexOf(s); };
  out.sort(function (a, b) {
    var ka = a.kind === 'bug' ? rank(a.severity) : 100;
    var kb = b.kind === 'bug' ? rank(b.severity) : 100;
    return ka !== kb ? ka - kb : (a.updated_at < b.updated_at ? 1 : -1);
  });
  return out;
})();

// ============================================================
// 进度台账追踪 mock（/projects 页新契约，2026-12-25 REQ-019）
// 三个只读接口镜像：/trace、/trace/reqs/{REQ}、/trace/timeline。
// 样例：项目 A 6 个功能点 REQ-011~REQ-016、12 轮（2 轮 legacy，cli/verify/test/deploy/
// regress/legacy/synced 七种 trigger 全覆盖，供表头单字标记联调）、稀疏结果、
// 每功能点 2~4 条 commits 与 ≥6 条 changes、时间线 ≥60 条供分页；
// 项目 B 为空项目（不在项目切换条里出现）。
// ============================================================
var TRACE_MOCK = (function () {
  var STATUS_ZH = { todo: '待办', doing: '进行', fixing: '修复中', delivered: '已交付', accepted: '已验收', shelved: '搁置', void: '作废' };
  // 类型/触发标签与后端 kindLabel / triggerLabel 逐字一致（mock 是设计参照，不得自造文案）
  var KIND_ZH = { item: '开项', status: '状态流转', note: '备注', commit: '提交', deploy: '部署', test: '新建用例',
    test_update: '更新用例', test_run: '测试轮次', intake: '用户点', progress: '进度台账', checkpoint: '续接点', migrate: '台账迁移' };
  var TRIGGER_ZH = { cli: '手动', verify: '验收重跑', test: '测试脚本', deploy: '部署前', regress: '回归脚本', commit: '提交门', legacy: '历史推算', synced: '同步补录' };
  var TRACE_IDS = { a1b2c3d4e5f6: 1, f6e5d4c3b2a1: 1 };

  function tsAt(day, hh, mm) {
    return '2026-12-' + pad2(day) + 'T' + pad2(hh) + ':' + pad2(mm) + ':00.000000000Z';
  }
  function padSha(seed) {
    var chars = '0123456789abcdef', s = '';
    for (var i = 0; i < 40; i++) s += chars[(seed * 7 + i * 13 + 3) % 16];
    return s;
  }
  function zhStatus(s) { return STATUS_ZH[s] || s; }

  var REQ_DEFS = [
    { id: 'REQ-011', title: '台账页项目切换条与深链定位（#req=REQ-xxx&proj=…）', status: 'delivered',
      statusFlow: ['doing', 'delivered'], created: tsAt(5, 9, 0), cday: 6,
      deliverable: '切换条 + 深链定位', source: '用户 12-05 拍板',
      tests: [
        { id: 'TC-111', title: '切换条只列有功能点/缺陷的项目', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestStaticTrace', expect: 'rc=0' },
        { id: 'TC-112', title: '深链 hash 读写往返（刷新后仍选中同一功能点）', kind: 'manual', cmd: '', expect: '地址栏 hash 与选中项一致' }
      ] },
    { id: 'REQ-012', title: '功能点 × 测试轮次主表与轮次翻页（最近 6 轮 / 只看全量）', status: 'delivered',
      statusFlow: ['doing', 'delivered'], created: tsAt(6, 9, 0), cday: 7,
      deliverable: '主表 + 轮次翻页', source: '用户 12-06 拍板',
      tests: [
        { id: 'TC-121', title: '主表列宽与单行省略（table-layout fixed）', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestStaticTracePage', expect: 'rc=0' },
        { id: 'TC-122', title: '轮次翻页与只看全量开关', kind: 'auto', cmd: 'node --check static/app.js', expect: 'rc=0' }
      ] },
    { id: 'REQ-013', title: '单功能点变化记录与用例 × 轮次矩阵（点格看输出）', status: 'doing',
      statusFlow: ['doing'], created: tsAt(7, 9, 30), cday: 8,
      deliverable: '变化记录 + 用例矩阵', source: '用户 12-07 拍板',
      tests: [
        { id: 'TC-131', title: '变化记录按时间倒序且每轮一条', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestTraceReqDetail', expect: 'rc=0' },
        { id: 'TC-132', title: '矩阵点格显示该次测试输出', kind: 'manual', cmd: '', expect: '输出与接口一致' }
      ] },
    { id: 'REQ-014', title: '项目时间线类型筛选与分页（before_seq 加载更多）', status: 'doing',
      statusFlow: ['doing'], created: tsAt(14, 9, 0), cday: 15,
      deliverable: '时间线筛选 + 分页', source: '用户 12-14 拍板',
      tests: [
        { id: 'TC-141', title: '时间线按类型筛选与倒序', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestTraceTimeline', expect: 'rc=0' },
        { id: 'TC-142', title: 'before_seq 分页 more 先 true 后 false', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestTraceTimelinePage', expect: 'rc=0' }
      ] },
    { id: 'REQ-015', title: '回归门状态条与页面内错误条统一（不用原生弹窗）', status: 'accepted',
      statusFlow: ['doing', 'delivered', 'accepted'], created: tsAt(8, 11, 0), cday: 9,
      deliverable: '回归门状态条 + 错误条', source: '用户 12-08 拍板',
      tests: [
        { id: 'TC-151', title: '接口 error 非空显示琥珀错误条', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestTraceBadDB', expect: 'rc=0' },
        { id: 'TC-152', title: '回归门状态条文案与配色', kind: 'manual', cmd: '', expect: '通过绿/未通过红' }
      ] },
    { id: 'REQ-016', title: '跨项目未决聚合点击跳转对应项目', status: 'fixing',
      statusFlow: ['doing', 'fixing'], created: tsAt(9, 10, 0), cday: 10,
      deliverable: '跨项目未决跳转', source: '用户 12-09 拍板',
      tests: [
        { id: 'TC-161', title: '未决行点击切到对应项目并刷新主表', kind: 'auto', cmd: 'go test ./internal/httpapi/ -run TestLedgerPendingOrder', expect: 'rc=0' },
        { id: 'TC-162', title: '空项目不出现在切换条', kind: 'manual', cmd: '', expect: '切换条无空项目' }
      ] }
  ];

  // 12 轮测试（2 轮 legacy 历史推算；第 10 轮为 only 定点复跑，留 1 条失败用例供筛选演示，
  // 最近一次全量回归仍是第 11 轮全绿；第 12 轮为同步补录 only 轮，覆盖 synced 标记）；
  // exec 值作用于该功能点全部 auto 用例
  var RUN_DEFS = [
    { round: 1, ts: tsAt(10, 2, 10), commit: '1a2b3c4', scope: 'legacy', trigger: 'legacy', legacy: true,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'partial', 'REQ-013': 'pass', 'REQ-014': 'none', 'REQ-015': 'fail' } },
    { round: 2, ts: tsAt(11, 3, 20), commit: '2b3c4d5', scope: 'legacy', trigger: 'legacy', legacy: true,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'pass', 'REQ-014': 'none', 'REQ-015': 'fail', 'REQ-016': 'pass' } },
    { round: 3, ts: tsAt(12, 4, 0), commit: '3c4d5e6', scope: 'full', trigger: 'cli', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'pass', 'REQ-014': 'none', 'REQ-015': 'pass', 'REQ-016': 'pass' } },
    { round: 4, ts: tsAt(13, 5, 30), commit: '4d5e6f7', scope: 'full', trigger: 'test', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'partial', 'REQ-013': 'pass', 'REQ-014': 'none', 'REQ-015': 'fail', 'REQ-016': 'pass' } },
    { round: 5, ts: tsAt(14, 6, 45), commit: '5e6f7a8', scope: 'full', trigger: 'verify', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'pass', 'REQ-014': 'none', 'REQ-015': 'pass', 'REQ-016': 'pass' } },
    { round: 6, ts: tsAt(15, 7, 10), commit: '6f7a8b9', scope: 'full', trigger: 'deploy', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'fail', 'REQ-014': 'none', 'REQ-015': 'pass', 'REQ-016': 'none' } },
    { round: 7, ts: tsAt(16, 8, 0), commit: '7a8b9c0', scope: 'only', scopeId: 'TC-131,TC-141', trigger: 'cli', legacy: false,
      exec: { 'REQ-013': 'pass', 'REQ-014': 'pass' } },
    { round: 8, ts: tsAt(17, 9, 15), commit: '8b9c0d1', scope: 'full', trigger: 'test', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'pass', 'REQ-014': 'pass', 'REQ-015': 'pass', 'REQ-016': 'pass' } },
    { round: 9, ts: tsAt(18, 10, 30), commit: '9c0d1e2', scope: 'full', trigger: 'deploy', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'pass', 'REQ-014': 'pass', 'REQ-015': 'pass', 'REQ-016': 'pass' } },
    // 第 10 轮 only 定点复跑：REQ-014 第二条用例失败（留一条 fail 供用例清单筛选演示）
    { round: 10, ts: tsAt(19, 9, 0), commit: 'a0b1c2d', scope: 'only', scopeId: 'TC-141,TC-142', trigger: 'cli', legacy: false,
      exec: { 'REQ-014': 'partial' } },
    // 第 11 轮：回归脚本全量跑（regress 标记）
    { round: 11, ts: tsAt(20, 8, 30), commit: 'b1c2d3e', scope: 'full', trigger: 'regress', legacy: false,
      exec: { 'REQ-011': 'pass', 'REQ-012': 'pass', 'REQ-013': 'pass', 'REQ-014': 'pass', 'REQ-015': 'pass', 'REQ-016': 'pass' } },
    // 第 12 轮：同步补录的定点轮（synced 标记，legacy=true 同后端同步补录轮次）
    { round: 12, ts: tsAt(21, 9, 10), commit: 'c2d3e4f', scope: 'only', scopeId: 'TC-111', trigger: 'synced', legacy: true,
      exec: { 'REQ-011': 'pass' } }
  ];

  function reqDef(rid) {
    for (var i = 0; i < REQ_DEFS.length; i++) if (REQ_DEFS[i].id === rid) return REQ_DEFS[i];
    return null;
  }

  // 稀疏结果：manual 用例不执行；roundResults[round][reqId] = [结果]
  var results = [];
  var roundResults = {};
  var testLatest = {};
  var AUTO_TOTAL = 0;
  var ALL_TOTAL = 0;
  REQ_DEFS.forEach(function (d) {
    ALL_TOTAL += d.tests.length;
    d.tests.forEach(function (t) { if (t.kind === 'auto') AUTO_TOTAL++; });
  });

  RUN_DEFS.forEach(function (rd) {
    rd.total = 0; rd.pass = 0; rd.fail = 0;
    roundResults[rd.round] = {};
    Object.keys(rd.exec).forEach(function (rid) {
      var mode = rd.exec[rid];
      if (mode === 'none') return;
      var def = reqDef(rid);
      var autos = def.tests.filter(function (t) { return t.kind === 'auto'; });
      var list = [];
      autos.forEach(function (t, idx) {
        var st = mode;
        if (mode === 'partial') st = idx === 0 ? 'pass' : 'fail';
        var dur = 420 + idx * 300 + rd.round * 17;
        var res = {
          run_id: 'run:mock-' + rd.round, round: rd.round, req_id: rid, test_id: t.id, status: st,
          rc: st === 'pass' ? 0 : 1, duration_ms: dur,
          output: st === 'pass'
            ? ('ok  ' + t.id + '\t' + (dur / 1000).toFixed(2) + 's\nPASS\n--- PASS: ' + t.id + ' (' + (dur / 1000).toFixed(2) + 's)')
            : ('--- FAIL: ' + t.id + ' (0.51s)\n' + t.id + '_test.go:42: 期望 rc=0，实际 rc=1\nFAIL\nFAIL\t' + rid + '\t0.52s'),
          ts: rd.ts
        };
        list.push(res);
        results.push({ run_id: res.run_id, round: rd.round, req_id: rid, test_id: t.id, status: st });
        rd.total++;
        if (st === 'pass') rd.pass++; else rd.fail++;
        testLatest[t.id] = { status: st, last_run: rd.ts, last_commit: rd.commit, last_round: rd.round };
      });
      roundResults[rd.round][rid] = list;
    });
    // 统一口径：total = pass + fail + skipped；skipped 只含未执行的用例（含人工用例）
    rd.skipped = Math.max(0, ALL_TOTAL - (rd.pass + rd.fail));
    rd.total = rd.pass + rd.fail + rd.skipped;
  });

  var runs = RUN_DEFS.map(function (rd) {
    return {
      id: 'run:mock-' + rd.round, round: rd.round, ts: rd.ts, commit: rd.commit,
      scope: rd.scope, scope_id: rd.scopeId || '', trigger: rd.trigger,
      trigger_label: TRIGGER_ZH[rd.trigger] || rd.trigger,
      total: rd.total, pass: rd.pass, fail: rd.fail, skipped: rd.skipped,
      duration_ms: rd.legacy ? 0 : (12000 + rd.round * 3450), legacy: !!rd.legacy
    };
  });

  function testsOf(def) {
    return def.tests.map(function (t) {
      var lt = testLatest[t.id] || { status: 'pending', last_run: '', last_commit: '', last_round: 0 };
      return { id: t.id, req_id: def.id, title: t.title, kind: t.kind, cmd: t.cmd, expect: t.expect,
        status: lt.status, last_run: lt.last_run, last_commit: lt.last_commit,
        last_round: Number(lt.last_round) || 0 };
    });
  }

  function commitsOf(def, idx) {
    var auto = def.tests.filter(function (t) { return t.kind === 'auto'; }).length;
    var finalSt = def.status;
    var snap = finalSt === 'todo' || finalSt === 'void';
    var midPass = (finalSt === 'doing' || finalSt === 'fixing') ? Math.max(0, auto - 1) : auto;
    var defs = [
      { ts: tsAt(def.cday, 10, 0), subject: 'feat(ledger): ' + def.id + ' 初版实现', files: ['internal/ledger/trace_read.go', 'internal/httpapi/tracepage.go'], pass: -1, statusAt: '', via: 'git' },
      { ts: tsAt(def.cday + 2, 14, 0), subject: 'feat(ui): ' + def.id + ' 界面打磨与单行省略', files: ['internal/httpapi/static/app.js', 'internal/httpapi/static/theme.css'], pass: midPass, statusAt: (finalSt === 'doing' || finalSt === 'fixing') ? finalSt : 'delivered', via: 'snapshot' },
      { ts: tsAt(def.cday + 4, 16, 0), subject: 'test: ' + def.id + ' 补充用例与回归验证', files: ['internal/httpapi/static_trace_test.go'], pass: midPass, statusAt: snap ? '' : finalSt, via: snap ? 'git' : 'snapshot' }
    ];
    var out = defs.map(function (c, k) {
      var sha = padSha(101 + idx * 3 + k);
      var isGit = c.via === 'git';
      return {
        sha: sha, short: sha.slice(0, 7), ts: c.ts, subject: c.subject, files: c.files,
        tests_pass: isGit ? -1 : c.pass, tests_total: isGit ? -1 : auto,
        status_at: isGit ? '' : c.statusAt, via: c.via
      };
    });
    out.reverse(); // 时间倒序
    return out;
  }

  // 事件流（时间线 + 功能点变化记录同源）：按时间升序分配 seq（1..N）
  var EVENTS = (function () {
    var evs = [];
    function add(ts, kind, ids, text, round, commit) {
      evs.push({ ts: ts, kind: kind, label: KIND_ZH[kind] || kind, item_id: ids[0] || '',
        item_ids: ids.slice(), text: text, round: round || 0, commit: commit || '' });
    }
    REQ_DEFS.forEach(function (def, idx) {
      add(def.created, 'item', [def.id], '开项：' + def.title);
      def.statusFlow.forEach(function (to, j) {
        var from = j === 0 ? 'todo' : def.statusFlow[j - 1];
        add(tsAt(def.cday, 12, 10 + j), 'status', [def.id], zhStatus(from) + ' → ' + zhStatus(to));
      });
      def.tests.forEach(function (t, j) {
        add(tsAt(def.cday, 9, 30 + j), 'test', [def.id], '新建用例 ' + t.id + ' ' + t.title);
      });
      commitsOf(def, idx).slice().reverse().forEach(function (c) {
        add(c.ts, 'commit', [def.id], '提交 ' + c.short + ' ' + c.subject, 0, c.short);
      });
      add(tsAt(def.cday + 1, 15, 0), 'note', [def.id], '备注：验收口径与用例一一对应，逐条核对');
      add(tsAt(def.cday + 3, 17, 20), 'note', [def.id], '备注：界面按 96rem 放宽，长标题单行省略悬停看全文');
      if (idx === 0 || idx === 2 || idx === 4) {
        add(tsAt(def.cday + 1, 18, 0), 'intake', [def.id], '用户点 #' + (3 + idx) + ' → ' + def.id);
      }
      if (idx === 0 || idx === 2 || idx === 5) {
        add(tsAt(19, 9, idx), 'progress', [], '进度台账：' + def.id.toLowerCase() + ' ' + def.status);
      }
    });
    // 每轮测试在时间线里是一条（不逐用例刷屏）
    RUN_DEFS.forEach(function (rd) {
      var ids = Object.keys(rd.exec).filter(function (rid) { return rd.exec[rid] !== 'none'; });
      if (!ids.length) return;
      add(rd.ts, 'test_run', ids, '第 ' + rd.round + ' 轮 ' + rd.pass + '/' + (rd.pass + rd.fail) + ' 通过（' + (TRIGGER_ZH[rd.trigger] || rd.trigger) + '）', rd.round, rd.commit);
    });
    add(tsAt(5, 8, 0), 'migrate', [], '台账迁移：v5 → v6 新增轮次表与结果表');
    add(tsAt(18, 10, 35), 'deploy', ['REQ-011', 'REQ-012'], '部署：Win 本地部署完成（zb.exe → E:\\.zcode_tool）', 0, '9c0d1e2');
    add(tsAt(18, 11, 0), 'checkpoint', ['REQ-011', 'REQ-013'], '续接点：台账页重做完成，待目视核对主表与时间线');
    evs.forEach(function (e, i) { e._i = i; });
    evs.sort(function (a, b) { return a.ts < b.ts ? -1 : a.ts > b.ts ? 1 : a._i - b._i; });
    evs.forEach(function (e, i) { e.seq = i + 1; delete e._i; });
    return evs;
  })();

  function changesOf(reqId) {
    var out = [];
    EVENTS.forEach(function (e) {
      if (e.item_ids.indexOf(reqId) < 0) return;
      var text = e.text;
      if (e.kind === 'test_run') {
        var list = roundResults[e.round][reqId] || [];
        var pass = list.filter(function (x) { return x.status === 'pass'; }).length;
        var rd = RUN_DEFS.filter(function (r) { return r.round === e.round; })[0];
        text = '第 ' + e.round + ' 轮 ' + pass + '/' + list.length + ' 通过（' + (TRIGGER_ZH[rd.trigger] || rd.trigger) + '）';
      }
      out.push({ seq: e.seq, ts: e.ts, kind: e.kind, label: e.label, text: text, round: e.round, commit: e.commit });
    });
    out.sort(function (a, b) { return b.seq - a.seq; });
    return out;
  }

  function reqSummary(def, idx) {
    var ts = testsOf(def);
    var auto = ts.filter(function (t) { return t.kind === 'auto'; }).length;
    var manual = ts.filter(function (t) { return t.kind === 'manual'; }).length;
    var pass = ts.filter(function (t) { return t.status === 'pass'; }).length;
    var fail = ts.filter(function (t) { return t.status === 'fail'; }).length;
    var pending = ts.filter(function (t) { return t.status === 'pending'; }).length;
    var lastRun = '';
    ts.forEach(function (t) { if (t.last_run && t.last_run > lastRun) lastRun = t.last_run; });
    var cs = commitsOf(def, idx);
    var chs = changesOf(def.id);
    var lch = null;
    for (var ci = 0; ci < chs.length; ci++) {
      if (chs[ci].kind !== 'test_run') { lch = chs[ci]; break; }
    }
    return {
      id: def.id, title: def.title, status: def.status, status_label: zhStatus(def.status),
      deliverable: def.deliverable || '', source: def.source || '',
      detail: 'task/2026-12-25-台账功能点追踪与界面重做.md',
      created_at: def.created, updated_at: cs[0].ts,
      tests: { total: ts.length, auto: auto, manual: manual, pass: pass, fail: fail, pending: pending, last_run: lastRun },
      commit_count: cs.length,
      last_commit: { sha: cs[0].sha, short: cs[0].short, ts: cs[0].ts, subject: cs[0].subject },
      last_change: lch ? { ts: lch.ts, kind: lch.kind, text: lch.text, round: lch.round, commit: lch.commit } : null
    };
  }

  function kindsList() {
    var order = ['commit', 'status', 'test_run', 'test', 'note', 'intake', 'item', 'deploy', 'progress', 'checkpoint', 'migrate'];
    var cnt = {};
    EVENTS.forEach(function (e) { cnt[e.kind] = (cnt[e.kind] || 0) + 1; });
    var out = [];
    order.forEach(function (k) { if (cnt[k]) out.push({ kind: k, label: KIND_ZH[k] || k, count: cnt[k] }); });
    return out;
  }

  function traceOf(id) {
    if (!TRACE_IDS[id]) return null;
    if (id !== 'a1b2c3d4e5f6') {
      return { id: id, root: 'E:/work/demo-app', schema_version: '6', reqs: [], bugs: [], runs: [], results: [],
        tests: [], kinds: [], gate: null,
        counts: { reqs: 0, bugs: 0, tests: 0, commits: 0, intakes_open: 0, rounds: 0 }, error: '' };
    }
    var allTests = [];
    REQ_DEFS.forEach(function (def) { allTests = allTests.concat(testsOf(def)); });
    return {
      id: id, root: 'F:/code/proj', schema_version: '6',
      reqs: REQ_DEFS.map(reqSummary), bugs: [], runs: runs, results: results, tests: allTests,
      kinds: kindsList(),
      gate: { fingerprint: 'abc123', status: 'pass', ts: tsAt(18, 10, 40), commit: '9c0d1e2', pass: AUTO_TOTAL, fail: 0 },
      counts: { reqs: REQ_DEFS.length, bugs: 0, tests: allTests.length, commits: REQ_DEFS.length * 3, intakes_open: 1, rounds: RUN_DEFS.length },
      error: ''
    };
  }

  function reqDetail(id, reqId) {
    function emptyDetail(err) {
      return { req: null, tests: [], commits: [], changes: [], rounds: [], error: err };
    }
    if (!TRACE_IDS[id]) return null;
    if (id !== 'a1b2c3d4e5f6') return emptyDetail(reqId + ' 不存在');
    var idx = -1;
    REQ_DEFS.forEach(function (d, i) { if (d.id === reqId) idx = i; });
    if (idx < 0) return emptyDetail(reqId + ' 不存在');
    var def = REQ_DEFS[idx];
    var rounds = [];
    RUN_DEFS.forEach(function (rd) {
      var list = roundResults[rd.round][def.id];
      if (!list || !list.length) return;
      var pass = list.filter(function (x) { return x.status === 'pass'; }).length;
      rounds.push({
        id: 'run:mock-' + rd.round, round: rd.round, ts: rd.ts, commit: rd.commit,
        scope: rd.scope, trigger: rd.trigger, trigger_label: TRIGGER_ZH[rd.trigger] || rd.trigger,
        total: list.length, pass: pass, fail: list.length - pass,
        results: list.map(function (x) {
          return { test_id: x.test_id, status: x.status, rc: x.rc, duration_ms: x.duration_ms, output: x.output, ts: x.ts };
        })
      });
    });
    return {
      req: reqSummary(def, idx), tests: testsOf(def), commits: commitsOf(def, idx),
      changes: changesOf(def.id), rounds: rounds, error: ''
    };
  }

  // 时间线：按时间倒序（同秒按 seq 倒序）——提交行显示提交时间，补记事件入库晚但时间早，
  // 按入库序号排会倒挂。响应带 next_before_ts / next_before_seq 游标（与后端契约一致）；
  // 请求同时支持 before_ts（优先）与 before_seq（旧游标）。
  function timeline(id, kindsParam, limitParam, beforeSeqParam, beforeTsParam) {
    if (!TRACE_IDS[id]) return null;
    if (id !== 'a1b2c3d4e5f6') return { items: [], more: false };
    var kinds = String(kindsParam || '').split(',').filter(function (k) { return !!k && !!KIND_ZH[k]; });
    var lim = parseInt(limitParam, 10);
    if (!(lim >= 1)) lim = 100;
    if (lim > 200) lim = 200;
    var before = parseInt(beforeSeqParam, 10);
    var beforeTs = String(beforeTsParam || '');
    var beforeN = isNaN(before) ? Infinity : before; // 只给 before_ts 时同秒条目一律跳过，防重复
    var desc = EVENTS.slice().sort(function (a, b) {
      if (a.ts !== b.ts) return a.ts < b.ts ? 1 : -1;
      return b.seq - a.seq;
    });
    var out = [];
    for (var i = 0; i < desc.length; i++) {
      var e = desc[i];
      if (kinds.length && kinds.indexOf(e.kind) < 0) continue;
      if (beforeTs) {
        if (e.ts > beforeTs) continue;
        if (e.ts === beforeTs && e.seq >= beforeN) continue;
      } else if (!isNaN(before) && before > 0 && e.seq >= before) continue;
      out.push({ seq: e.seq, ts: e.ts, kind: e.kind, label: e.label, item_id: e.item_id,
        item_ids: e.item_ids.slice(), text: e.text, round: e.round, commit: e.commit });
      if (out.length > lim) break;
    }
    var more = out.length > lim;
    if (more) out = out.slice(0, lim);
    var last = out.length ? out[out.length - 1] : null;
    return { items: out, more: more,
      next_before_ts: last ? last.ts : '', next_before_seq: last ? last.seq : 0 };
  }

  return { trace: traceOf, reqDetail: reqDetail, timeline: timeline };
})();

// —— 设置中心（/settings，2026-11-29 M3/M4）契约 mock ——
// 形状对齐 internal/httpapi/settings.go 与 searchkey.go 的响应；POST 后可变
// 状态就地更新，供页面保存→回读闭环预览（?mock=1 脱机）。
var SEARCHKEYS = {
  exa: { configured: true, fingerprint: 'abcd…wxyz' },
  tavily: { configured: false, fingerprint: null }
};
var SUBAGENT_CFG = { max_concurrency: 10, max_configured: false, always_background: true, bg_configured: false };
var SUBAGENT_AGENTS = [
  { name: 'coder', model: 'new-provider-2/deepseek-v4.1-flash', thought_level: 'high' },
  { name: 'scout', model: '', thought_level: '' },
  { name: 'reviewer', model: 'local-glm/GLM-5.3', thought_level: '' } // 只有 model：页面「不成对」标黄分支
];
var SUBAGENT_CANDS = [
  { id: 'new-provider-2/deepseek-v4.1-flash', provider: 'new-provider-2', model: 'deepseek-v4.1-flash' },
  { id: 'local-glm/GLM-5.3', provider: 'local-glm', model: 'GLM-5.3' }
];

window.ZB_MOCK = {
  serve: function (method, url, body) {
    var qi = url.indexOf('?');
    var path = qi < 0 ? url : url.slice(0, qi);
    var q = parseQuery(qi < 0 ? '' : url.slice(qi + 1));
    var m, i;

    // —— 基础 ——
    if (method === 'GET' && path === '/api/health') return ok({ ok: true, version: '2.0.0-mock' });
    if (method === 'GET' && path === '/api/stats') {
      // T3：待审数与列表同源过滤忽略签名（徽标与列表长度一致，对齐 Go 端
      // listVisibleCandidates 口径；knowledge 候选不受忽略表影响）。
      var igStat = ignoredSigSet();
      return ok({ lessons: LESSONS.length * 21, knowledge: KNOWLEDGE.length * 11,
        env: ENV.length,
        candidates: CANDIDATES.filter(function (c) {
          return c.status === 'candidate' && (c.kind === 'knowledge' || !igStat[c.signature]);
        }).length });
    }

    // —— 检索（q 可选：无 q=浏览模式，按命中数降序；契约 v2 由 T1b 实现）——
    if (method === 'GET' && path === '/api/lessons') {
      var ql = (q.q || '').toLowerCase();
      var rows = !ql ? LESSONS.slice().sort(function (a, b) { return b.hit_count - a.hit_count; })
        : LESSONS.filter(function (x) {
            return (x.title + '\n' + x.body + '\n' + x.shard).toLowerCase().indexOf(ql) >= 0;
          });
      var lim = Math.min(Number(q.limit) || 20, 200);
      return ok({ results: rows.slice(0, lim) });
    }
    if (method === 'GET' && path === '/api/knowledge') {
      var qk = (q.q || '').toLowerCase();
      var krows = !qk ? KNOWLEDGE.slice() : KNOWLEDGE.filter(function (x) {
        return (x.title + '\n' + x.summary + '\n' + x.aliases + '\n' + x.shard).toLowerCase().indexOf(qk) >= 0;
      });
      var klim = Math.min(Number(q.limit) || 200, 200);
      return ok({ results: krows.slice(0, klim), limit: klim });
    }
    // 环境速查（env 栏）：浏览=hit_count 降序（mock 样例已预排序，slice 稳定）、
    // q 命中 title/summary/tags/body；body 恒内联（mock 简化，真实端点 full=1 才附）。
    if (method === 'GET' && path === '/api/env') {
      var qe = (q.q || '').toLowerCase();
      var erows = !qe ? ENV.slice() : ENV.filter(function (x) {
        return (x.title + '\n' + x.summary + '\n' + x.tags + '\n' + (x.body || '')).toLowerCase().indexOf(qe) >= 0;
      });
      var elim = Math.min(Number(q.limit) || 200, 200);
      return ok({ results: erows.slice(0, elim), limit: elim });
    }

    // —— 候选（列表/详情/promote/dismiss/ignore/unignore，形状对齐现有实现）——
    // T3 读侧过滤：kind=lesson 且签名命中忽略表的行不下发（对齐 Go 端
    // listVisibleCandidates；knowledge 候选天然不受影响）。
    if (method === 'GET' && path === '/api/candidates') {
      var igList = ignoredSigSet();
      return ok({ candidates: CANDIDATES.filter(function (c) {
        return c.status === (q.status || 'candidate') && (c.kind === 'knowledge' || !igList[c.signature]);
      }) });
    }
    // T3 忽略名单（只读）：待审数与 id 锚点动态重算（mock 内 ignore/dismiss
    // 会改表），锚点取该签名最小 id 行（对齐 Go 端 CandidateStatsBySignature）。
    if (method === 'GET' && path === '/api/candidates/ignored') {
      return ok({ ignored: IGNORED.map(function (ig) {
        var rows = CANDIDATES.filter(function (c) { return c.signature === ig.signature; });
        return {
          signature: ig.signature, created: ig.created, note: ig.note,
          candidates: rows.filter(function (c) { return c.status === 'candidate'; }).length,
          id: rows.length ? Math.min.apply(null, rows.map(function (c) { return c.id; })) : 0
        };
      }) });
    }
    m = path.match(/^\/api\/candidates\/(\d+)$/);
    if (method === 'GET' && m) {
      var c = CANDIDATES.filter(function (x) { return x.id === Number(m[1]); })[0];
      if (!c) return { ok: false, code: 404, data: { error: 'candidate ' + m[1] + ' 不存在' } };
      return ok(Object.assign({}, c, { sessions: CAND_SESSIONS[c.id] || [] }));
    }
    m = path.match(/^\/api\/candidates\/(\d+)\/(promote|dismiss)$/);
    if (method === 'POST' && m) {
      var cc = CANDIDATES.filter(function (x) { return x.id === Number(m[1]); })[0];
      if (!cc) return { ok: false, code: 404, data: { error: 'candidate ' + m[1] + ' 不存在' } };
      cc.status = m[2] === 'promote' ? 'promoted' : 'dismissed';
      if (m[2] === 'promote') {
        var b = body || {};
        if (!b.summary || !b.root_cause || !b.fix) {
          return { ok: false, code: 400, data: { error: 'summary/root_cause/fix 三者必填非空' } };
        }
        return ok({ op: 'add', entry: { entry_id: 'le-new-' + cc.id, shard: b.shard, ref: '97', title: b.summary,
          date_raw: b.date, body: '97 | ' + b.date + ' | ' + b.summary + ' | ' + b.root_cause + ' | ' + b.fix, hit_count: 1 } });
      }
      return ok({ op: 'dismiss' });
    }

    // —— v15 行级恢复（undismiss）：仅 dismissed 可翻回 candidate（对齐 Go 端
    //    守卫：promoted/rejected 终态→409；candidate 态重复恢复幂等 200）——
    m = path.match(/^\/api\/candidates\/(\d+)\/undismiss$/);
    if (method === 'POST' && m) {
      var uc = CANDIDATES.filter(function (x) { return x.id === Number(m[1]); })[0];
      if (!uc) return { ok: false, code: 404, data: { error: 'candidate ' + m[1] + ' 不存在' } };
      if (uc.status === 'promoted' || uc.status === 'rejected') {
        return { ok: false, code: 409, data: { error: 'candidate ' + m[1] + ' 状态=' + uc.status + '，已定性终态不可恢复待审' } };
      }
      uc.status = 'candidate';
      return ok({ id: uc.id, status: 'candidate' });
    }

    // —— T3 签名级持久忽略（ignore/unignore）：终态守卫与幂等语义对齐 Go 端
    //    （promoted/rejected→409；行状态不动，仅维护 IGNORED 名单）——
    m = path.match(/^\/api\/candidates\/(\d+)\/(ignore|unignore)$/);
    if (method === 'POST' && m) {
      var ic = CANDIDATES.filter(function (x) { return x.id === Number(m[1]); })[0];
      if (!ic) return { ok: false, code: 404, data: { error: 'candidate ' + m[1] + ' 不存在' } };
      if (m[2] === 'ignore') {
        if (ic.status === 'promoted' || ic.status === 'rejected') {
          return { ok: false, code: 409, data: { error: 'candidate ' + m[1] + ' 状态=' + ic.status + '，已定性终态不可忽略' } };
        }
        if (!IGNORED.some(function (ig) { return ig.signature === ic.signature; })) {
          IGNORED.push({ signature: ic.signature, created: new Date().toISOString(),
            note: '候选 #' + ic.id + '（' + ic.status + '）', candidates: 0, id: ic.id });
        }
        return ok({ id: ic.id, signature: ic.signature, ignored: true });
      }
      // unignore：按 id 反查签名删名单行；不在表=幂等 200（DELETE 零匹配同款）
      IGNORED = IGNORED.filter(function (ig) { return ig.signature !== ic.signature; });
      return ok({ id: ic.id, signature: ic.signature, ignored: false });
    }

    // —— AI 起草（v14 F2）：mock 确定性中文样例（零模型循环，只验前端接线；
    //    契约=POST 后返回 {summary,root_cause,fix}，真实端点由后端接 agent
    //    单轮生成，无 key 时 400 中文指路）——
    m = path.match(/^\/api\/candidates\/(\d+)\/draft$/);
    if (method === 'POST' && m) {
      var dc = CANDIDATES.filter(function (x) { return x.id === Number(m[1]); })[0];
      if (!dc) return { ok: false, code: 404, data: { error: 'candidate ' + m[1] + ' 不存在' } };
      return ok({
        summary: 'mock 草稿：' + String(dc.representative || dc.signature || '候选').slice(0, 36),
        root_cause: 'mock 根因（确定性样例）：代表证据对应的触发条件未被前置校验拦截',
        fix: 'mock 正确模式（确定性样例）：按根因补前置检查或改走既定通道，复现命令验证后入库'
      });
    }

    // —— 知识入库通道（T3：submit 双模式 + approve 采纳；校验器与 Go 端
    //    fail-closed 同源镜像——title/shard/aliases/summary 非空、正文 ≥200
    //    字且含代码围栏或「## 」小节，错误逐项中文指明；mode 缺省回落
    //    approve、kind/status 守卫次序与响应字段均对齐 Go 实现）——
    if (method === 'POST' && path === '/api/knowledge/submit') {
      var kb = body || {};
      var kbMiss = [];
      if (!kb.title) kbMiss.push('标题');
      if (!kb.shard) kbMiss.push('知识域');
      if (!kb.aliases) kbMiss.push('别名');
      if (!kb.summary) kbMiss.push('一句话摘要');
      if (kbMiss.length) return { ok: false, code: 400, data: { error: '缺少必填项: ' + kbMiss.join('/') } };
      if (!kb.body || kb.body.length < 200) {
        return { ok: false, code: 400, data: { error: '正文不足 200 字（当前 ' + (kb.body ? kb.body.length : 0) + '），须含说明与示例' } };
      }
      if (kb.body.indexOf('```') < 0 && kb.body.indexOf('## ') < 0) {
        return { ok: false, code: 400, data: { error: '正文须含代码围栏（```）或至少一个「## 」小节标题' } };
      }
      kb.mode = kb.mode || 'approve';
      if (kb.mode !== 'approve' && kb.mode !== 'auto') {
        return { ok: false, code: 400, data: { error: 'mode 须为 approve|auto' } };
      }
      if (kb.mode === 'auto') {
        var kadd = addMockKnowledge(kb);
        return ok({ ok: true, op: 'added', entry_id: kadd.entry_id, ref: 'kb-' + kadd.id });
      }
      var nc = {
        id: nextMockCandId(), kind: 'knowledge', signature: 'know: ' + kb.title, status: 'candidate',
        created: new Date().toISOString(), representative: kb.summary, count: 1,
        suggested_shard: kb.shard, sessions_count: 0,
        title: kb.title, shard: kb.shard, aliases: kb.aliases, summary: kb.summary, body: kb.body
      };
      CANDIDATES.push(nc);
      return ok({ ok: true, op: 'pending', candidate_id: nc.id });
    }
    if (method === 'POST' && path === '/api/knowledge/approve') {
      var ab = body || {};
      var ac = CANDIDATES.filter(function (x) { return x.id === Number(ab.id); })[0];
      if (!ac) return { ok: false, code: 404, data: { error: 'candidate ' + ab.id + ' 不存在' } };
      // 守卫次序对齐 Go ApproveKnowledgeCandidate：先 status（409）后 kind
      // （400——ErrInput 哨兵，须走 /api/candidates/{id}/promote）。
      if (ac.status !== 'candidate') {
        return { ok: false, code: 409, data: { error: 'candidate ' + ac.id + ' 状态=' + ac.status + '，仅 candidate 可采纳' } };
      }
      if (ac.kind !== 'knowledge') {
        return { ok: false, code: 400, data: { error: 'candidate ' + ac.id + ' 是 lesson 候选，走 /api/candidates/{id}/promote' } };
      }
      var akn = addMockKnowledge({
        title: ab.title || ac.title, shard: ab.shard || ac.shard, aliases: ab.aliases || ac.aliases,
        summary: ab.summary || ac.summary, body: ab.body || ac.body
      });
      ac.status = 'promoted';
      // 响应形状镜像 Go 实现（knowledge_submit.go）：entry 嵌套 entry_id/shard/
      // ref/title（计划契约的顶层 entry_id 由前端双形态兼容层收口）。
      return ok({ ok: true, op: 'added', id: ac.id, status: 'promoted',
        entry: { entry_id: akn.entry_id, shard: akn.shard, ref: 'kb-' + akn.id, title: akn.title } });
    }

    // —— 用量（days=N|all，v3 四档 1/7/30/all；per-model 聚合 + days[] 日序列）——
    if (method === 'GET' && path === '/api/usage') {
      // v14 缺省档「全部」：前端恒显式传参，mock 缺参回落 all(90) 与页面
      // 默认一致；Go 直连缺省仍 30（defaultUsageDays 兜底不动），两者不等价
      var n = q.days === 'all' || q.days == null || q.days === '' ? 90
        : Math.min(Math.max(Number(q.days) || 30, 1), 90);
      if (!USAGE_CACHE[n]) USAGE_CACHE[n] = genUsage(n);
      return ok(USAGE_CACHE[n]);
    }

    // —— 会话（列表 /api/sessions?date= → {date,sessions[]}）——
    if (method === 'GET' && path === '/api/sessions') {
      var d = q.date || dateOf(-1);
      return ok({ date: d, sessions: SESSION_DAYS[d] || [] });
    }
    m = path.match(/^\/api\/sessions\/([\w.-]+)\/anomalies$/);
    if (method === 'GET' && m) {
      var det = ANOMALY_DETAILS[m[1]];
      if (!det) return { ok: false, code: 404, data: { error: '该会话无异常详情（mock 仅样例会话有）' } };
      return ok(det);
    }
    // —— 会话导出（/api/sessions/{id}/export?fmt=md）契约桩：真实端点回
    //    裸 md 附件（Content-Type text/markdown + Content-Disposition 双段
    //    文件名），响应体即纯 md 文本，mock data 镜像同形态；mock 页按钮已
    //    切提示层不走 fetch，此桩兜底 api 层调用。——
    m = path.match(/^\/api\/sessions\/([\w.-]+)\/export$/);
    if (method === 'GET' && m) {
      if ((q.fmt || 'md') !== 'md') return { ok: false, code: 400, data: { error: '仅支持 fmt=md' } };
      return ok('# 会话导出（mock）\n\n> 会话 `' + m[1] + '`\n\n---\n\n## 🧑 用户\n\nmock 模式导出样例文本。\n');
    }

    // —— 会话页错误统计图（v3 P4）：全库聚合降序 ——
    if (method === 'GET' && path === '/api/errors/summary') return ok(ERRORS_SUMMARY);

    // —— usage 页异常趋势图（T2）：days∈{7,30,0}（0=全部），非法值回落 7
    //    （与 Go 端缺省一致；30 与 0 的 mock 序列同为 30 天全量） ——
    if (method === 'GET' && path === '/api/errors/trend') {
      var td = Number(q.days);
      return ok({ days: errTrendRows((td === 30 || td === 0) ? td : 7) });
    }

    // —— usage 页性能面板（v4.5）：days∈{7,30,0}（0=全部），非法回落 7
    //    （与 Go 端 parseTrendDays 同源；30 与 0 的 mock 序列同为 30 天） ——
    if (method === 'GET' && path === '/api/perf/trend') {
      var pd = Number(q.days);
      return ok({ days: perfTrendRows((pd === 30 || pd === 0) ? pd : 7) });
    }

    // —— usage 页按项目消耗（v4.5）：固定 5 目录样例（含长尾段截断） ——
    if (method === 'GET' && path === '/api/dirs') {
      return ok(DIRS_MOCK);
    }

    // —— M3 耗时明细：轮次列表 / 单轮下钻 / perf 会话与工具排行（下钻 404
    //    口径镜像后端：轮不存在中文指路）——
    m = path.match(/^\/api\/sessions\/([\w.-]+)\/turns\/([\w.-]+)$/);
    if (method === 'GET' && m) {
      var tdDetail = turnDetailFor(m[1], m[2]);
      if (!tdDetail) return { ok: false, code: 404, data: { error: '轮 ' + m[2] + ' 不存在' } };
      return ok(tdDetail);
    }
    m = path.match(/^\/api\/sessions\/([\w.-]+)\/turns$/);
    if (method === 'GET' && m) return ok(turnsFor(m[1]));
    if (method === 'GET' && path === '/api/perf/sessions') {
      // limit 镜像后端 400 口径（latency.go handlePerfSessions）：给出即须
      // 正整数否则 400 'limit 须为正整数'；>500 截断；缺省全量。
      var psLimRaw = q.limit;
      var psLim = 0;
      if (psLimRaw !== undefined && psLimRaw !== '') {
        if (!/^\d+$/.test(psLimRaw) || Number(psLimRaw) < 1) {
          return { ok: false, code: 400, data: { error: 'limit 须为正整数' } };
        }
        psLim = Math.min(Number(psLimRaw), 500);
      }
      return ok({ days: parseInt(q.days, 10) || 7,
        sessions: psLim > 0 ? PERF_SESSIONS.slice(0, psLim) : PERF_SESSIONS });
    }
    if (method === 'GET' && path === '/api/perf/tools') {
      return ok({ days: parseInt(q.days, 10) || 7, tools: PERF_TOOLS });
    }

    // —— usage 页请求速度折线（2026-11-25 v2 按模型分线）：from/to 毫秒
    //    过滤（from=0/缺=不过滤），1s 桶直出（mock 240 点，sampled=false） ——
    if (method === 'GET' && path === '/api/usage/speed') {
      var spFrom = Number(q.from) || 0, spTo = Number(q.to) || Date.now();
      return ok(speedMock(spFrom, spTo));
    }

    // —— review 页围栏拦截（B1）：days 缺省 7，非法 1..365 整数 400
    //    （与 Go 端严格校验一致）——
    if (method === 'GET' && path === '/api/guard/hits') {
      var gdRaw = q.days || '';
      var gd = gdRaw === '' ? 7 : Number(gdRaw);
      if (gdRaw !== '' && (!/^\d+$/.test(gdRaw) || gd < 1 || gd > 365)) {
        return { ok: false, code: 400, data: { error: 'days 须为 1..365 的整数' } };
      }
      return ok(guardHitsMock(gd));
    }

    // —— review 页围栏规则管理（B2）：GET 全量清单 / POST 四动作 ——
    if (method === 'GET' && path === '/api/guard/rules') {
      return ok(guardRulesMock());
    }
    if (method === 'POST' && path === '/api/guard/rules') {
      var rb = body || {};
      if (rb.action === 'toggle_builtin') {
        var tb = GUARD_RULES.builtin.filter(function (b) { return b.id === rb.id; })[0];
        if (!tb) return { ok: false, code: 400, data: { error: '未知内置规则 id: ' + rb.id } };
        if (typeof rb.enabled !== 'boolean') return { ok: false, code: 400, data: { error: 'toggle_builtin 需要 id 与 enabled' } };
        tb.enabled = rb.enabled;
      } else if (rb.action === 'add_user') {
        var nr = rb.rule || {};
        if (!nr.pattern || !nr.reason || !nr.kind) {
          return { ok: false, code: 400, data: { error: 'rule 需要 kind/pattern/reason（pattern 须为合法正则）' } };
        }
        if (nr.kind !== 'deny' && nr.kind !== 'ask') {
          return { ok: false, code: 400, data: { error: 'kind 非法（仅 deny|ask）' } };
        }
        nr.id = nr.id || ('U-0' + (GUARD_RULES.user_rules.length + 1));
        nr.tool = nr.tool || 'bash';
        nr.source = nr.source || 'manual';
        nr.created = nr.created || new Date().toISOString();
        nr.enabled = true;
        nr.hits = 0;
        GUARD_RULES.user_rules.push(nr);
      } else if (rb.action === 'toggle_user') {
        var tu = GUARD_RULES.user_rules.filter(function (u) { return u.id === rb.id; })[0];
        if (!tu) return { ok: false, code: 404, data: { error: '用户规则不存在: ' + rb.id } };
        tu.enabled = rb.enabled;
      } else if (rb.action === 'remove_user') {
        var before = GUARD_RULES.user_rules.length;
        GUARD_RULES.user_rules = GUARD_RULES.user_rules.filter(function (u) { return u.id !== rb.id; });
        if (GUARD_RULES.user_rules.length === before) {
          return { ok: false, code: 404, data: { error: '用户规则不存在: ' + rb.id } };
        }
      } else if (rb.action === 'add_allow') {
        // 路径校验与 Go 端 validateAllowPath 同口径镜像：非空、绝对
        // （盘符带分隔符/UNC/POSIX 斜杠）或 ~ 家目录形态；相对路径 400。
        var ap = String(rb.path || '').trim();
        var apOk = ap === '~' || ap.indexOf('~/') === 0 || ap.indexOf('~\\') === 0 ||
          (ap.length >= 3 && ap.charAt(1) === ':' && /[a-zA-Z]/.test(ap.charAt(0)) && (ap.charAt(2) === '/' || ap.charAt(2) === '\\')) ||
          ap.indexOf('\\\\') === 0 || (ap.length > 1 && ap.charAt(0) === '/');
        if (!apOk) {
          return { ok: false, code: 400, data: { error: 'path 须为绝对路径或 ~/ 家目录形态（相对路径拒绝）: ' + ap } };
        }
        // 重复判定按（目录性，normalize 形态）身份——同后端 allowPathIndex
        // 镜像：斜杠归一+尾分隔符收敛+小写（Windows 大小写不敏感）。
        var apId = (ap.slice(-1) === '/' || ap.slice(-1) === '\\' ? 'd|' : 'f|') +
          ap.replace(/\\/g, '/').replace(/\/+$/, ap.slice(-1) === '/' || ap.slice(-1) === '\\' ? '/' : '').toLowerCase();
        var dup = GUARD_RULES.allow_paths.some(function (e) {
          var s = String(e || '').trim();
          var id = (s.slice(-1) === '/' || s.slice(-1) === '\\' ? 'd|' : 'f|') +
            s.replace(/\\/g, '/').replace(/\/+$/, s.slice(-1) === '/' || s.slice(-1) === '\\' ? '/' : '').toLowerCase();
          return id === apId;
        });
        if (dup) {
          return { ok: false, code: 400, data: { error: '白名单条目已存在: ' + ap } };
        }
        GUARD_RULES.allow_paths.push(ap);
      } else if (rb.action === 'remove_allow') {
        var rp = String(rb.path || '').trim();
        var rpIdx = -1;
        for (var i = 0; i < GUARD_RULES.allow_paths.length; i++) {
          if (GUARD_RULES.allow_paths[i].trim() === rp) { rpIdx = i; break; }
        }
        if (rpIdx < 0) {
          return { ok: false, code: 404, data: { error: '白名单条目不存在: ' + rp } };
        }
        GUARD_RULES.allow_paths.splice(rpIdx, 1);
      } else if (rb.action === 'update_allow') {
        // 原位改写（镜像真后端：判重排除自身、原位替换；mock 无文件系统
        // 不做目录自动补全——该语义由真后端 autoDirSuffix 提供）。
        var up = String(rb.path || '').trim(), unp = String(rb.new_path || '').trim();
        if (!up || !unp) {
          return { ok: false, code: 400, data: { error: 'update_allow 需要 path 与 new_path' } };
        }
        var upIdx = -1;
        for (var ui = 0; ui < GUARD_RULES.allow_paths.length; ui++) {
          if (GUARD_RULES.allow_paths[ui].trim() === up) { upIdx = ui; break; }
        }
        if (upIdx < 0) {
          return { ok: false, code: 404, data: { error: '白名单条目不存在: ' + up } };
        }
        var upId = (unp.slice(-1) === '/' || unp.slice(-1) === '\\' ? 'd|' : 'f|') +
          unp.replace(/\\/g, '/').replace(/\/+$/, unp.slice(-1) === '/' || unp.slice(-1) === '\\' ? '/' : '').toLowerCase();
        var upDup = GUARD_RULES.allow_paths.some(function (e, ei) {
          if (ei === upIdx) return false; // 判重排除自身
          var s = String(e || '').trim();
          var id = (s.slice(-1) === '/' || s.slice(-1) === '\\' ? 'd|' : 'f|') +
            s.replace(/\\/g, '/').replace(/\/+$/, s.slice(-1) === '/' || s.slice(-1) === '\\' ? '/' : '').toLowerCase();
          return id === upId;
        });
        if (upDup) {
          return { ok: false, code: 400, data: { error: '白名单条目已存在: ' + unp } };
        }
        GUARD_RULES.allow_paths[upIdx] = unp;
      } else {
        return { ok: false, code: 400, data: { error: 'action 须为 toggle_builtin|add_user|toggle_user|remove_user|add_allow|remove_allow|update_allow' } };
      }
      return ok(guardRulesMock());
    }

    // —— ops：徽标 / 定时 / key / 手动触发 / 报告 / 统计 ——
    if (method === 'GET' && path === '/api/ops/summary') return ok(OPS_SUMMARY);
    if (path === '/api/ops/schedule') {
      if (method === 'GET') return ok({ enabled: SCHEDULE.enabled, time: SCHEDULE.time, tasks: SCHEDULE.tasks.map(function (t) { return { name: t.name, enabled: t.enabled, time: t.time }; }), api_key_set: SCHEDULE.api_key_set, last_run: SCHEDULE.last_run, last_status: SCHEDULE.last_status, model: SCHEDULE.model, base_url: SCHEDULE.base_url, max_turns: SCHEDULE.max_turns, budget_tokens: SCHEDULE.budget_tokens, disallowed_tools: SCHEDULE.disallowed_tools, repo_dir: SCHEDULE.repo_dir });
      var sb = body || {};
      // tasks 先整体校验后应用（与 Go 端一致：任一非法即 400，不留半应用；
      // time 校验=格式+范围，对齐 Go validTime）。
      var validTime = function (v) {
        if (!/^\d{2}:\d{2}$/.test(v)) return false;
        var h = Number(v.slice(0, 2)), mi = Number(v.slice(3, 5));
        return h <= 23 && mi <= 59;
      };
      if (Array.isArray(sb.tasks)) {
        for (var i = 0; i < sb.tasks.length; i++) {
          var tp = sb.tasks[i];
          if (tp.name !== 'integrate' && tp.name !== 'tune') return { ok: false, code: 400, data: { error: '未知任务名: ' + tp.name } };
          if (tp.time && !validTime(tp.time)) return { ok: false, code: 400, data: { error: '任务 ' + tp.name + ' 的 time 须为 HH:MM（00:00-23:59）' } };
        }
      }
      if (sb.time && !/^\d{2}:\d{2}$/.test(sb.time)) return { ok: false, code: 400, data: { error: 'time 须为 HH:MM' } };
      if (typeof sb.max_turns === 'number' && sb.max_turns < 0) return { ok: false, code: 400, data: { error: 'max_turns 须为非负整数（0=恢复缺省 40）' } };
      // 顶层 enabled/time 是旧通道：先应用，再应用 tasks（后者可覆盖——Go 同序）。
      if (sb.time) SCHEDULE.tasks[0].time = sb.time;
      if (typeof sb.enabled === 'boolean') SCHEDULE.tasks[0].enabled = sb.enabled;
      if (Array.isArray(sb.tasks)) {
        sb.tasks.forEach(function (tp) {
          SCHEDULE.tasks.forEach(function (t) {
            if (t.name !== tp.name) return;
            if (tp.time) t.time = tp.time;
            if (typeof tp.enabled === 'boolean') t.enabled = tp.enabled;
          });
        });
      }
      SCHEDULE.enabled = SCHEDULE.tasks[0].enabled;
      SCHEDULE.time = SCHEDULE.tasks[0].time;
      if (typeof sb.model === 'string') SCHEDULE.model = sb.model || 'local-glm/GLM-5.3';
      if (typeof sb.base_url === 'string') SCHEDULE.base_url = sb.base_url || 'https://open.bigmodel.cn/api/anthropic';
      if (typeof sb.max_turns === 'number') SCHEDULE.max_turns = sb.max_turns || 40;
      if (typeof sb.budget_tokens === 'number') SCHEDULE.budget_tokens = sb.budget_tokens || 500000;
      if (Array.isArray(sb.disallowed_tools)) SCHEDULE.disallowed_tools = sb.disallowed_tools.length ? sb.disallowed_tools : ['AskUserQuestion'];
      if (typeof sb.repo_dir === 'string') SCHEDULE.repo_dir = sb.repo_dir;
      return ok({ enabled: SCHEDULE.enabled, time: SCHEDULE.time, tasks: SCHEDULE.tasks.map(function (t) { return { name: t.name, enabled: t.enabled, time: t.time }; }), model: SCHEDULE.model, base_url: SCHEDULE.base_url, max_turns: SCHEDULE.max_turns, budget_tokens: SCHEDULE.budget_tokens, disallowed_tools: SCHEDULE.disallowed_tools, repo_dir: SCHEDULE.repo_dir });
    }
    if (method === 'POST' && path === '/api/ops/apikey') {
      SCHEDULE.api_key_set = !!(body && body.api_key);
      return ok({ api_key_set: SCHEDULE.api_key_set });
    }
    if (method === 'POST' && path === '/api/ops/run') {
      var runTask = (body && body.task) || 'integrate';
      if (runTask !== 'integrate' && runTask !== 'tune') return { ok: false, code: 400, data: { error: '未知任务名: ' + runTask } };
      if (!SCHEDULE.api_key_set) return { ok: false, code: 409, data: { error: 'API key 未配置：先在设置卡配置 key（blocked，不空跑）' } };
      SCHEDULE.last_run = new Date().toLocaleString('sv-SE').replace('T', ' ');
      SCHEDULE.last_status = 'running';
      return ok({ started: true, task: runTask });
    }
    if (method === 'GET' && path === '/api/ops/reports') return ok(REPORTS);
    m = path.match(/^\/api\/ops\/reports\/(\d{4}-\d{2}-\d{2})$/);
    if (method === 'GET' && m) return ok({ date: m[1], html: reportHTML(m[1], q.task) });
    // tune 结构化建议闭环：GET 列表（impl_running+合并后 suggests，D2c 形状）
    // / POST 状态流转（返回附 triggered/queued；mock 恒模拟无 key 只记录，
    // 供无 key 分支预览——配 key 的 started 分支由真实后端提供）。
    if (method === 'GET' && path === '/api/ops/tune-suggest') {
      return ok({ impl_running: false, suggests: JSON.parse(JSON.stringify(TUNE_SUGGESTS)) });
    }
    if (method === 'POST' && path === '/api/ops/tune-suggest') {
      var sug = TUNE_SUGGESTS.filter(function (s) { return s.date === body.date; })[0];
      if (!sug) return { ok: false, code: 404, data: { error: '该日期无建议文件' } };
      var si = sug.items.filter(function (x) { return x.id === body.id; })[0];
      if (!si) return { ok: false, code: 404, data: { error: '建议项不存在' } };
      if (['accepted', 'ignored'].indexOf(body.status) < 0) {
        return { ok: false, code: 400, data: { error: 'status 须为 accepted|ignored' } };
      }
      si.status = body.status;
      // 采纳（accepted）在 mock 恒模拟无 key 场景（triggered=no-key）；
      // guard-rule 采纳即合入通道已随 Go 端退役删除（2026-10-09 审计轮）。
      var resp = JSON.parse(JSON.stringify(sug));
      resp.triggered = 'none';
      resp.queued = false;
      if (body.status === 'accepted') {
        resp.triggered = 'no-key';
      }
      return ok(resp);
    }
    if (method === 'GET' && path === '/api/ops/stats') {
      var sc = OPS_STATS[q.scope || 'session'];
      if (!sc) return { ok: false, code: 400, data: { error: 'scope 须为 session|day|all' } };
      // v11 T4：session 视图支持 limit/offset 分段（镜像后端契约——limit>0
      // 切片+total=全量行数；limit 缺省/0=全量但仍带 total；day/all 不分段）。
      if ((q.scope || 'session') !== 'session') return ok(sc);
      var all = sc.rows || [];
      var lim = parseInt(q.limit, 10) || 0;
      var off = Math.max(0, parseInt(q.offset, 10) || 0); // 负 offset 归 0（对齐后端 ops.go clamp：parseInt('-5') 为 truthy，slice 负索引会从尾部起算返回错误段）
      if (lim <= 0) return ok({ scope: sc.scope, window: sc.window, rows: all, total: all.length });
      return ok({ scope: sc.scope, window: sc.window, rows: all.slice(off, off + lim), total: all.length });
    }

    // —— 设置中心（2026-11-29 M3/M4）：搜索 Key 指纹 / 子代理并发 / 模型钉扎 ——
    if (method === 'GET' && path === '/api/ops/searchkeys') {
      return ok({ exa: SEARCHKEYS.exa, tavily: SEARCHKEYS.tavily });
    }
    if (method === 'POST' && path === '/api/ops/searchkeys') {
      var skBody = body || {};
      var skRestart = false;
      var skApply = function (which, raw) {
        var key = String(raw === null || raw === undefined ? '' : raw).trim();
        if (key === '') { SEARCHKEYS[which] = { configured: false, fingerprint: null }; return; }
        SEARCHKEYS[which] = { configured: true, fingerprint: key.length >= 12 ? key.slice(0, 4) + '…' + key.slice(-4) : null };
        if (which === 'exa') skRestart = true;
      };
      if (Object.prototype.hasOwnProperty.call(skBody, 'exa_key')) skApply('exa', skBody.exa_key);
      if (Object.prototype.hasOwnProperty.call(skBody, 'tavily_key')) skApply('tavily', skBody.tavily_key);
      return ok({ exa: SEARCHKEYS.exa, tavily: SEARCHKEYS.tavily, restart_required: skRestart });
    }
    if (method === 'GET' && path === '/api/settings/subagent') {
      return ok({
        max_concurrency: { value: SUBAGENT_CFG.max_concurrency, default: 10,
          path: 'C:/Users/mock/.zcode/cli/config.json', configured: SUBAGENT_CFG.max_configured },
        always_background: { value: SUBAGENT_CFG.always_background, default: true,
          path: 'C:/Users/mock/.zcode/v2/setting.json', configured: SUBAGENT_CFG.bg_configured },
        restart_required: true
      });
    }
    if (method === 'POST' && path === '/api/settings/subagent') {
      var saBody = body || {};
      var saWrote = false;
      var saKeys = Object.keys(saBody);
      for (var ski = 0; ski < saKeys.length; ski++) {
        if (saKeys[ski] !== 'max_concurrency' && saKeys[ski] !== 'always_background') {
          return { ok: false, code: 400, data: { error: '请求体非法（未知字段）: ' + saKeys[ski] } };
        }
      }
      if (Object.prototype.hasOwnProperty.call(saBody, 'max_concurrency')) {
        var saMc = saBody.max_concurrency;
        if (saMc === null) { SUBAGENT_CFG.max_configured = false; SUBAGENT_CFG.max_concurrency = 10; }
        else {
          if (typeof saMc !== 'number' || saMc !== Math.floor(saMc) || saMc <= 0) {
            return { ok: false, code: 400, data: { error: 'max_concurrency 须为 >0 的整数' } };
          }
          SUBAGENT_CFG.max_concurrency = saMc;
          SUBAGENT_CFG.max_configured = true;
        }
        saWrote = true;
      }
      if (Object.prototype.hasOwnProperty.call(saBody, 'always_background')) {
        var saAb = saBody.always_background;
        if (saAb === null) { SUBAGENT_CFG.bg_configured = false; SUBAGENT_CFG.always_background = true; }
        else {
          if (typeof saAb !== 'boolean') return { ok: false, code: 400, data: { error: 'always_background 须为布尔' } };
          SUBAGENT_CFG.always_background = saAb;
          SUBAGENT_CFG.bg_configured = true;
        }
        saWrote = true;
      }
      if (!saWrote) return { ok: false, code: 400, data: { error: '至少提供 max_concurrency 或 always_background 之一' } };
      return ok({ ok: true, backup: 'config.json.bak-20261129-120000.000000000',
        backups: { config: 'config.json.bak-20261129-120000.000000000' }, restart_required: true });
    }
    if (method === 'GET' && path === '/api/settings/subagent-models') {
      return ok({
        agents: SUBAGENT_AGENTS.map(function (a) {
          return { name: a.name, model: a.model, thought_level: a.thought_level,
            has_pair: (!!a.model) === (!!a.thought_level) };
        }),
        candidates: SUBAGENT_CANDS,
        thought_levels: [],
        thought_levels_source: 'unverified'
      });
    }
    if (method === 'POST' && path === '/api/settings/subagent-models') {
      var smBody = body || {};
      var smName = String(smBody.agent || '');
      var smRow = null;
      for (var smi = 0; smi < SUBAGENT_AGENTS.length; smi++) {
        if (SUBAGENT_AGENTS[smi].name === smName) { smRow = SUBAGENT_AGENTS[smi]; break; }
      }
      if (!smRow) return { ok: false, code: 404, data: { error: 'agent 不存在: ' + smName } };
      var smModel = String(smBody.model === null || smBody.model === undefined ? '' : smBody.model).trim();
      var smLevel = String(smBody.thought_level === null || smBody.thought_level === undefined ? '' : smBody.thought_level).trim();
      if (smModel !== '') {
        if (smModel.indexOf('/') < 0) {
          return { ok: false, code: 400, data: { error: 'model 须为 provider/model 形态（含 /）' } };
        }
        if (smLevel === '') {
          return { ok: false, code: 400, data: { error: 'model 与 thought_level 必须成对给出' } };
        }
      } else {
        smLevel = '';
      }
      smRow.model = smModel;
      smRow.thought_level = smLevel;
      return ok({ ok: true, agent: smName, model: smModel, thought_level: smLevel,
        backup: smName + '.md.bak-20261129-120000.000000000', restart_required: true });
    }

    // —— 项目台账四端点（只读契约；/projects 页）——
    if (method === 'GET' && path === '/api/ledger/projects') {
      return ok({ projects: LEDGER_MOCK.projects });
    }
    var ledgerIdMatch = path.match(/^\/api\/ledger\/projects\/([0-9a-f]{12})$/);
    if (method === 'GET' && ledgerIdMatch) {
      var ld = LEDGER_MOCK.detail[ledgerIdMatch[1]];
      if (!ld) return { ok: false, code: 404, data: { error: '台账库不存在: ' + ledgerIdMatch[1] } };
      return ok(ld);
    }
    var ledgerEvMatch = path.match(/^\/api\/ledger\/projects\/([0-9a-f]{12})\/events$/);
    if (method === 'GET' && ledgerEvMatch) {
      var led = LEDGER_MOCK.detail[ledgerEvMatch[1]];
      if (!led) return { ok: false, code: 404, data: { error: '台账库不存在' } };
      var lev = led.events || [];
      var levLim = parseInt(q.limit, 10) || 0;
      if (q.item) lev = lev.filter(function (e) { return e.item_id === q.item; });
      if (levLim > 0) lev = lev.slice(0, levLim);
      return ok({ events: lev });
    }
    // 最新续接点（M4）：无 checkpoint 项目返回 null（页面渲染「从未」，不报错）
    var ledgerCpMatch = path.match(/^\/api\/ledger\/projects\/([0-9a-f]{12})\/checkpoint$/);
    if (method === 'GET' && ledgerCpMatch) {
      var lcd = LEDGER_MOCK.detail[ledgerCpMatch[1]];
      if (!lcd) return { ok: false, code: 404, data: { error: '台账库不存在' } };
      return ok({ checkpoint: lcd.checkpoint || null });
    }
    // —— 进度台账追踪三端点（REQ-019，只读契约；/projects 页新接口）——
    var traceMatch = path.match(/^\/api\/ledger\/projects\/([0-9a-f]{12})\/trace$/);
    if (method === 'GET' && traceMatch) {
      var tdata = TRACE_MOCK.trace(traceMatch[1]);
      if (!tdata) return { ok: false, code: 404, data: { error: '台账库不存在: ' + traceMatch[1] } };
      return ok(tdata);
    }
    var traceReqMatch = path.match(/^\/api\/ledger\/projects\/([0-9a-f]{12})\/trace\/reqs\/([A-Za-z0-9_-]+)$/);
    if (method === 'GET' && traceReqMatch) {
      var tdetail = TRACE_MOCK.reqDetail(traceReqMatch[1], decodeURIComponent(traceReqMatch[2]));
      if (!tdetail) return { ok: false, code: 404, data: { error: '台账库不存在: ' + traceReqMatch[1] } };
      return ok(tdetail);
    }
    var traceTlMatch = path.match(/^\/api\/ledger\/projects\/([0-9a-f]{12})\/trace\/timeline$/);
    if (method === 'GET' && traceTlMatch) {
      var tlData = TRACE_MOCK.timeline(traceTlMatch[1], q.kinds || '', q.limit, q.before_seq, q.before_ts || '');
      if (!tlData) return { ok: false, code: 404, data: { error: '台账库不存在: ' + traceTlMatch[1] } };
      return ok(tlData);
    }
    if (method === 'GET' && path === '/api/ledger/pending') {
      return ok({ pending: LEDGER_MOCK.pending });
    }

    // —— 状态条三端点（/statusbar 设置页 + 注入侧契约，2026-11-24 M3）——
    // state=injected/writable=false 典型样例（Program Files 装机常态：已注入、
    // 页面只读提示走 CLI）；config POST 按后端 statusbarPatchConfig 同规则
    // 校验（白名单六键/范围/全量替换），400 形态可脱机预演错误提示链。
    // side_open：侧栏 zb 按钮打开方式（external=系统默认浏览器（缺省，独立
    // 进程）｜overlay=独占右侧内容区·会话完全让位｜fullscreen=ZCode 全幅｜
    // embedded=与内置浏览器并列），与后端 defaultStatusbarConfig 同值。
    var SB_SIDE_OPEN = ['overlay', 'fullscreen', 'embedded', 'external'];
    var SB_CFG = { version: 1, color: '',
      font_family: "Consolas, 'Cascadia Code', monospace",
      font_size: 16, gap: 10, letter_spacing: 1, side_open: 'external' };
    // —— 双派（子代理）三源开关（2026-12-02）：默认全关；POST 部分更新，
    //    三白名单键非布尔 400、未知键忽略（与后端 handleDualDispatchConfigPost
    //    同规则）。 ——
    var DP_KEYS = ['scout', 'reviewer', 'architect'];
    var DP_CFG = { version: 1, scout: false, reviewer: false, architect: false };
    // —— 模型上下文上限（2026-11-26 批次 B′）：provider_config.json 的
    //    contextWindow 读写契约。样例值取真实档位（glm 系 450000 /
    //    deepseek 600000）；本端点契约无密钥字段，mock 不携带密钥。 ——
    var SB_CTX = { exists: true, rules: [
        { model_id: 'glm-t', provider_id: 'prov-b', context_window: 450000, max_output_tokens: null, compact_point: 405000 },
        { model_id: 'ds-t', provider_id: 'prov-b', context_window: 600000, max_output_tokens: 18000, compact_point: 569000 },
        { model_id: 'builtin-t', provider_id: 'prov-a', context_window: 450000, max_output_tokens: null, compact_point: 405000 }
      ], providers: [
        { id: 'prov-a', name: 'test-a' }, { id: 'prov-b', name: 'test-b' }
      ] };
    function sbCtxCompact(w, maxOut) {  // 与 app.js ctxCompact 同式
      var mo = (maxOut == null || maxOut <= 0) ? 32000 : maxOut;
      var lo = Math.floor(w * 8 / 100);
      if (lo < 21000) lo = 21000;
      return w - Math.min(mo, lo) - 13000;
    }
    if (method === 'GET' && path === '/api/statusbar/summary') {
      // 镜像注入侧 sid 语义（statusbar.js readSid + 服务端 parseSid）：合法
      // 形态且非 draft 才在载荷带上该会话标识，否则默认三档形状零变化。
      var sbSid = q.sid || '';
      // turns/requests 固定样例（T4 轮次段；真实端点仅 sid 精确分支非 null，
      // 三档回落为 null——mock 恒给值以便脱机预览段落渲染）。cache_hit_pct=
      // 会话累计口径（T5，与原生圆圈一致）。T6 会话起止/T7 窗口样例：
      // context_window 来自 provider_config.json 匹配，缺失时真实端点为 null
      // 且前端不显示百分比。
      var sbSum = { ok: true, tok_s: 12.3, ttft_ms: 452, ctx_tokens: 45200,
        cache_hit_pct: 98.1, turns: 2, requests: 120,
        session_started_at: new Date(Date.now() - 7200000).toISOString(),
        last_turn_at: new Date(Date.now() - 300000).toISOString(),
        // 末轮会话（2026-12-09）：running=false 的空闲态样例，开始比结束早
        // 60s；契约字段必须齐（真实端点恒输出两键）。
        last_turn_started_at: new Date(Date.now() - 360000).toISOString(),
        turn_running: false,
        context_window: 450000,
        updated_at: new Date().toISOString() };
      if (/^[A-Za-z0-9_-]{1,255}$/.test(sbSid) && sbSid !== 'draft') sbSum.sid = sbSid;
      return ok(sbSum);
    }
    if (method === 'GET' && path === '/api/statusbar/config') {
      return ok({ ok: true, config: SB_CFG });
    }
    if (method === 'POST' && path === '/api/statusbar/config') {
      var sbNext = { version: 1, color: SB_CFG.color, font_family: SB_CFG.font_family,
        font_size: SB_CFG.font_size, gap: SB_CFG.gap, letter_spacing: SB_CFG.letter_spacing,
        side_open: SB_CFG.side_open };
      for (var sbk in (body || {})) {
        if (!Object.prototype.hasOwnProperty.call(body, sbk)) continue;
        var sbv = body[sbk];
        if (sbk === 'color') {
          if (typeof sbv !== 'string' || !(sbv === '' || /^#[0-9a-fA-F]{3,8}$/.test(sbv) || /^rgba?\([^)]*\)$/.test(sbv))) {
            return { ok: false, code: 400, data: { error: 'color 非法（空串=自动跟随界面，或 ^#RGB 3~8 位十六进制 / rgb()/rgba() 表达式）' } };
          }
          sbNext.color = sbv;
        } else if (sbk === 'font_family') {
          if (typeof sbv !== 'string' || Array.from(sbv).length > 80) {
            return { ok: false, code: 400, data: { error: 'font_family 非法（字符串且 ≤80 字符）' } };
          }
          sbNext.font_family = sbv;
        } else if (sbk === 'font_size') {
          if (typeof sbv !== 'number' || sbv !== Math.floor(sbv) || sbv < 8 || sbv > 20) {
            return { ok: false, code: 400, data: { error: 'font_size 非法（8~20 整数）' } };
          }
          sbNext.font_size = sbv;
        } else if (sbk === 'gap') {
          if (typeof sbv !== 'number' || sbv !== Math.floor(sbv) || sbv < 0 || sbv > 40) {
            return { ok: false, code: 400, data: { error: 'gap 非法（0~40 整数）' } };
          }
          sbNext.gap = sbv;
        } else if (sbk === 'letter_spacing') {
          if (typeof sbv !== 'number' || sbv !== Math.floor(sbv) || sbv < -2 || sbv > 10) {
            return { ok: false, code: 400, data: { error: 'letter_spacing 非法（-2~10 整数）' } };
          }
          sbNext.letter_spacing = sbv;
        } else if (sbk === 'side_open') {
          // 取值域=契约常量（大小写敏感）；非字符串同拒——与后端 statusbarPatchConfig 同规则
          if (SB_SIDE_OPEN.indexOf(sbv) < 0) {
            return { ok: false, code: 400, data: { error: 'side_open 非法（external=系统默认浏览器（缺省），overlay=独占·zb 覆盖层，fullscreen=ZCode 全幅，embedded=并排·ZCode 内置浏览器）: ' + sbv } };
          }
          sbNext.side_open = sbv;
        } else {
          return { ok: false, code: 400, data: { error: '未知键 ' + sbk + '（白名单: color/font_family/font_size/gap/letter_spacing/side_open）' } };
        }
      }
      SB_CFG = sbNext;
      return ok({ ok: true, config: SB_CFG });
    }
    if (method === 'GET' && path === '/api/dualdispatch/config') {
      return ok({ ok: true, config: DP_CFG });
    }
    if (method === 'POST' && path === '/api/dualdispatch/config') {
      var dpNext = { version: 1, scout: DP_CFG.scout, reviewer: DP_CFG.reviewer, architect: DP_CFG.architect };
      for (var dpk in (body || {})) {
        if (!Object.prototype.hasOwnProperty.call(body, dpk)) continue;
        if (DP_KEYS.indexOf(dpk) < 0) continue;  // 未知键忽略
        if (typeof body[dpk] !== 'boolean') {
          return { ok: false, code: 400, data: { error: dpk + ' 须为布尔' } };
        }
        dpNext[dpk] = body[dpk];
      }
      DP_CFG = dpNext;
      return ok({ ok: true, config: DP_CFG });
    }
    if (method === 'GET' && path === '/api/statusbar/state') {
      return ok({ ok: true, asar: 'C:/Program Files/ZCode/resources/app.asar', port: 7900,
        injected: true, writable: false, state: 'injected',
        backup_exists: true, backup_size_match: true, needs_reinstall: false });
    }
    if (method === 'GET' && path === '/api/statusbar/ctxwindow') {
      return ok({ ok: true, exists: SB_CTX.exists, rules: SB_CTX.rules, providers: SB_CTX.providers });
    }
    if (method === 'POST' && path === '/api/statusbar/ctxwindow') {
      // 校验与后端 handleCtxWindowPost 同规则（模型名/窗口范围；文件级拒写
      // 三态在 mock 恒存在态不触发）。
      var cxBody = body || {};
      var cxMid = typeof cxBody.model_id === 'string' ? cxBody.model_id.trim() : '';
      var cxPid = typeof cxBody.provider_id === 'string' ? cxBody.provider_id.trim() : '';
      var cxW = cxBody.context_window;
      if (!cxMid || cxMid.length > 200) {
        return { ok: false, code: 400, data: { error: 'model_id 须为非空模型名（≤200 字符）' } };
      }
      if (typeof cxW !== 'number' || cxW !== Math.floor(cxW) || cxW < 48000 || cxW > 10000000) {
        return { ok: false, code: 400, data: { error: 'context_window 须为 48000~10000000 的整数' } };
      }
      var cxHit = null;
      for (var ci = 0; ci < SB_CTX.rules.length; ci++) {
        var cxR = SB_CTX.rules[ci];
        if (cxR.model_id.toLowerCase() !== cxMid.toLowerCase()) continue;
        if (cxPid && cxR.provider_id === cxPid) { cxHit = cxR; break; }
        if (!cxHit) cxHit = cxR;  // 单键兜底（与后端匹配序同）
      }
      var cxMo = cxHit && cxHit.max_output_tokens != null ? cxHit.max_output_tokens : null;
      var cxAct = 'updated';
      if (cxHit) { cxHit.context_window = cxW; }
      else {
        cxAct = 'added';
        cxHit = { model_id: cxMid, provider_id: cxPid, context_window: cxW, max_output_tokens: null };
        SB_CTX.rules.push(cxHit);
      }
      cxHit.compact_point = sbCtxCompact(cxW, cxMo);
      return ok({ ok: true, action: cxAct, rule: cxHit, backup: 'provider_config.json.bak-20261126-120000.000000000' });
    }

    return null; // 未 mock 的端点走真实 fetch
  }
};
})();
