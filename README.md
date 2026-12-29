# zb — ZCode 状态条 · 知识库 · 安全围栏

简体中文 | [English](README.en.md)

**zb 是面向 ZCode 的本地优先、单文件增强工具，支持 Windows、macOS 和 Linux。**
它通过 ZCode 的 hook 与 MCP 接口接入，补上 ZCode 本身没有的运维能力：
输入框下的实时状态条与可复制的失败详情、会话启动自动注入的教训与知识库、文件写入围栏、
token 用量看板、会话导出、任务与进度追踪，以及每天自动执行的知识整理。

所有东西都跑在你自己的机器上——一个静态 Go 程序，不需要运行时，没有遥测，不消耗 token。

适用于 **Windows x64、macOS（Apple Silicon 与 Intel）和 Linux x64 上的 ZCode**。

**搜索关键词**：ZCode 状态条、ZCode 插件、ZCode 扩展、ZCode MCP 服务、ZCode hooks、
ZCode 知识库、ZCode 用量统计、ZCode 围栏、跨平台开发工具。

---

## 解决的问题

| ZCode 里的痛点 | zb 怎么解决 |
| --- | --- |
| 报错提示一闪而过，鼠标还没移上去就消失了；对话里的失败也翻不回来 | **状态条失败徽标**：输入框下方显示 `⚠ N`。点开后是失败详情面板，汇总**模型请求失败、工具调用失败、自动重试前的失败尝试**三类；同一条错误自动聚合成 `×2`、`×3`，错误全文可选中，每一行有**复制**按钮，顶部还有**复制全部**。见[截图](#截图)。 |
| 同一个坑，AI 下个会话又踩一遍 | **教训与知识库**：`SessionStart` 钩子在预算内注入最常用的教训、近 7 天新增和环境速查；MCP 工具与 FTS5 全文检索（对中文友好）按需查询；新教训先进候选队列（`lessons_submit` → 候选 → 在 `/kb` 页人工审核）。 |
| 不知道 token 花在哪、哪个模型慢、缓存命中多少 | **用量与速度看板**：状态条实时显示 `tok/s`、上下文占用、缓存命中率、轮次/请求数；`/usage` 页按日期/模型/项目拆分，展示缓存占比、费用折算与错误趋势。 |
| AI 乱改项目目录外的文件，或者把密钥写错地方 | **围栏（PreToolUse 钩子）**：内置规则加用户规则，返回 `allow` / `ask` / `deny`；项目外写入默认拒绝，密钥内容写到 `secret/` 以外直接拒绝，每次命中都记日志可查。 |
| 长任务跑到一半停了：流中断后空响应、停在待确认、子代理挂起没人管 | **Stop 钩子守卫**：空响应自动续跑、交付守卫、子代理未决守卫、待拍板措辞检测；再加 `wait` / `log` / `batch` 三个 MCP 工具兜长任务。 |
| Windows/MSYS 下 shell 引号转义老是出错，脚本内容被悄悄改坏 | **结构化执行**：`run_script`（python/go 代码用 JSON 直传，不经 shell）、`run_exec`（argv 原样直传）、`net_fetch`（直连 → 代理 → 镜像自动回退，并列出试过哪些通道）。 |
| 对话、跨会话、换机器后进度就丢了 | **台账、续接点和追踪**：每项目一本台账，`zb ledger resume` 一条命令恢复上下文；带真实提交依据的进度条目；需求与测试用例互相对应并有回归门；任务计划文件可用 `task check` / `task verify` 自动核对。 |
| 知识整理和候选审核全靠手工 | **确定性整理引擎**：每天定时跑 `integrate`（候选去重、临时文件清理）和 `tune`（规则建议），不调用模型、不需要 API key；只有你主动配置了密钥才会走可选的模型审核。 |

---

## 截图

> Web 界面截图使用演示数据（`?mock=1`）；状态条失败面板是用真实 `statusbar.js` 渲染的演示数据；
> 状态条实拍来自真实 ZCode 会话。图中不包含真实会话内容或个人隐私信息。

**状态条失败详情** —— 点击 `⚠ N` 打开面板：模型失败、工具失败、重试失败，按错误聚合，可复制：

![状态条失败详情](docs/screenshots/statusbar-failures.png)

**ZCode 里的实时状态条** —— `⚡ tok/s · 上下文占用（K + 百分比）· 缓存命中 · 轮次/请求数`：

![实时状态条](docs/screenshots/statusbar-live.png)

**用量统计（`/usage`）** —— token 用量、缓存命中占比、按模型拆分、峰值与费用窗口：

![用量统计](docs/screenshots/usage.png)

**知识库（`/kb`）** —— 候选 / 教训 / 知识 / 环境速查四分栏，带全文检索与人工审核：

![知识库](docs/screenshots/kb.png)

**状态条设置** —— 样式预设、上下文上限与实时预览（`/settings#statusbar`）：

![状态条设置](docs/screenshots/statusbar.png)

---

## 特色与优势

- **专为 ZCode 打造，跨平台**：同一个程序覆盖 Windows、macOS、Linux，注册 ZCode 的 hook、
  MCP 服务、可选的输入框状态条注入（asar 补丁）以及本地 Web 界面。
- **单文件零依赖**：纯 Go + 纯 Go SQLite（`modernc.org/sqlite`），`CGO_ENABLED=0`，不需要 Node、Python 或任何运行时。
- **本地优先、保护隐私**：知识、教训、用量和会话数据全部留在本机数据目录；没有遥测、不上传云端、没有隐藏的外部请求。
- **默认不花 token**：注入、检索、用量统计、围栏和每日整理都是确定性代码。只有可选功能（自动采纳建议、语义审核候选）会调用模型，而且必须由你先配置 `base_url` 和密钥。
- **崩溃可恢复、操作可审计**：事件溯源写入 `changelog.jsonl`，写路径单事务；`zb rebuild` 全量重放重建，`zb verify` 核对条数与字节，围栏命中全程留痕。
- **双机同步**：changelog 是纯文本，适合 git 中转；`sync-push` / `sync-pull` 按条目对账，冲突时宁可拒绝也不覆盖。
- **开源免费**（MIT）。

---

## 安装

### 下载

1. 到 [Releases](https://github.com/fenyue/zb/releases/latest) 下载对应平台的文件：

   | 平台 | 文件 |
   | --- | --- |
   | Windows x64 | `zb.exe` |
   | macOS Apple Silicon | `zb-darwin-arm64` |
   | macOS Intel | `zb-darwin-amd64` |
   | Linux x64 | `zb-linux-amd64` |

2. 放到任意目录（macOS/Linux 先 `chmod +x`）。
3. 把 hook 和 MCP 注册到 ZCode（读改写合并，幂等），然后做一次体检：

   ```bash
   ./zb install
   ./zb doctor
   ```

4. 重启 ZCode，让 hook 和 MCP 配置生效。
5. 可选——安装输入框下方的状态条：

   ```bash
   ./zb statusbar install   # Windows 会弹 UAC；macOS 需要在终端里授权“App 管理”
   ./zb statusbar check     # 查看状态：injected / clean / needs_reinstall
   ./zb statusbar remove
   ```

`zb install` 只改 `~/.zcode/cli/config.json` 里属于它自己的 hook/MCP 条目；`zb uninstall` 也只移除指向本程序的注册。
跨平台完整步骤（双机同步、数据迁移、卸载回滚）见 [docs/SETUP.md](docs/SETUP.md)。

### 从源码构建

要求 Go 1.26+（见 `go.mod`）。

```bash
git clone https://github.com/fenyue/zb.git && cd zb
bash scripts/build.sh          # Windows: scripts\build.cmd
./dist/zb install && ./dist/zb doctor
```

构建产物在 `dist/`（仅作暂存，已被 gitignore）。程序可放在任意位置，hook/MCP 注册记录的是绝对路径，
换位置后重新运行一次 `install` 即可。

### 数据目录

程序与数据分开存放。默认数据位置：

- **Windows**：按字母顺序扫描 `D:`…`Z:`，选第一个存在 `<盘>:\.zcode_data` 的盘，
  取 `<盘>:\.zcode_data\db`；都不存在则用 `~/.zcode_data/db`。
- **macOS / Linux**：`~/.zcode_data/db`。

数据目录下还有 `backup/`（重建留档）、`ledger/`（每个项目一本台账）、`exec-stats.jsonl`（执行统计）等，首次使用时自动创建。

---

## 功能细节

### 1. 状态条（注入 ZCode）

`zb statusbar install` 往 ZCode 渲染层的 `app.asar` 写入一小段加载器（等长补丁，保留原始备份）。
状态条脚本本身实时从本地 `zb serve` 拉取，所以改样式和逻辑不需要再动 asar。

- **显示内容**：`⚡ tok/s`、上下文占用 `303.9K (67.5%)`、缓存命中率 `97.3%`、`17轮 320次`。
  点状态条本身会弹出详情：生成速度、首字延迟、会话开始时间、末轮时间、数据时刻。
- **失败详情**：`⚠ N` 徽标统计当前会话和直接子会话的失败：
  - 模型请求失败（`status='error'`）以及重试后成功之前那次失败尝试（`status='completed'` 但带错误信息）；
  - 工具调用失败（`tool_usage.status='error'`）；
  - 用户主动取消和闲时哨兵不计入。
  点开是独立面板，按 `(类型, 名称, 错误类型, 错误信息)` 聚合显示 `×N`；工具失败行头显示「工具 <工具名>」。
  每一行有**复制**按钮，面板顶部有**复制全部**，错误文本可以拖选。
- **设置**：颜色、字体、字号、间距、字距五个样式项，以及模型上下文上限、侧栏入口开关，都在
  `/settings#statusbar`；保存后约 10 秒内自动生效。
- **容错**：`zb serve` 不可达时自动隐身、恢复后重现；脚本支持热更新。

### 2. 教训与知识库

- **自动注入**：`SessionStart` 钩子（`zb inject`）在预算内注入高频教训、近 7 天新增和环境速查；
  上下文压缩后只注入续接点指针，不重复灌知识。
- **按需检索**：MCP 工具 `lessons_query`、`knowledge_query`、`env_query`，加 `grep` / `glob`
  （封装 ripgrep）。FTS5 trigram 索引，中文/日文子串也能搜到。
- **统一写入口**：`PutEntry` 单事务：index + content 双库落盘后追加 `changelog.jsonl`。
  通过 MCP 提交的新教训、新知识先进候选队列，在 `/kb` 页面或命令行人工审核。
- **崩溃恢复**：`zb rebuild` 校验 changelog 后全量重放重建双库；`zb verify` 核对计数、哈希与逐字节往返。

### 3. 围栏（PreToolUse 钩子）

`zb guard` 读取工具调用 JSON，按内置规则加用户规则返回 `allow` / `ask` / `deny`：

- `deny`：写项目目录以外、密钥内容写到 `secret/` 以外、未知的 `/dev/*` 目标；
- `ask`：删除项目外路径、无法静态核验的写操作（ZCode 会弹批准窗口）；
- `allow`：白名单路径和项目内操作。

命中记录追加到数据根 `guard-hits.jsonl`。规则和路径白名单用 `zb rule` 管理。

### 4. 用量统计与 Web 界面

`zb serve` 在同一进程里承载 MCP stdio、HTTP API 和 Web 界面（`127.0.0.1:7900`，端口文件 `~/.zcode/zb.port`）。
`zb ui` 打开浏览器；加 `?mock=1` 可用演示数据离线预览界面。

页面：`/kb`（知识库与候选审核）、`/usage`（用量 / 缓存 / 模型 / 项目 / 错误趋势）、`/sessions`（会话列表与导出）、
`/projects`（每项目台账）、`/review`（每日整理报告与设置）、`/statusbar`（状态条安装态与预览）、
`/settings`（定时任务、Agent 密钥、搜索 Key、状态条、围栏、界面、子代理统一设置）。

计费口径：每行记录一次请求，`input_tokens` 已包含 `cache_read`；实时上下文 = `MAX(input)`，真实新增 = `SUM(input − cache_read)`。

### 5. 会话、项目与可追踪

- **会话导出**：`zb export-session <ref> [-o out.md] [--pdf]` 把一个 ZCode 会话导出成 Markdown 或 PDF；
  `/sessions` 页的导出按钮和 `GET /api/sessions/{id}/export?fmt=md` 同源。
- **项目台账**：每个项目一个 SQLite 库，存放在数据根 `ledger/` 下，记录需求、缺陷和事件。
  `zb ledger checkpoint` / `zb ledger resume` 一条命令读写续接点。
- **进度**：`zb progress add/list/show/sync` 记录进度条目；`done` 必须附真实提交号；
  `zb progress sync` 把进度块渲染进 `AGENTS.md`（或任何带标记块的文档）。
- **需求-用例追踪**：`zb trace add-req / add-test / update-test / run / status / timeline / at / export`
  把需求、测试用例和提交快照连起来，并带回归门。
- **计划文件**：`zb task check <文件>` 只读核对 `task/*.md` 计划格式；`zb task verify <文件>`
  逐条重跑自动验收项，报告每条期望值与实际值。

### 6. 结构化执行工具

| 工具 | 作用 |
| --- | --- |
| `run_script` | 用 JSON 直传一段 python/go 单文件代码执行（不经 shell，无转义问题）；Go 代码按内容哈希缓存，复跑约 19ms。 |
| `run_exec` | 任意可执行文件，argv 原样直传（空格、引号、反斜杠和 `/PID /T` 等开关都不会被改写）。 |
| `net_fetch` | HTTP(S) 抓取，直连 → 本地代理 → 镜像自动回退，返回 `tried` 列表；`save_to` 支持二进制安全落盘。 |
| `wait` | 等条件成立：文件出现/包含/变化、端口、进程、HTTP、命令；替代盲等。 |
| `log` | 尾读/读取日志文件，正则筛选、计数、按偏移续读。 |
| `batch` | 并发执行多条独立命令（默认 4 路，上限 8），一条失败不影响其他。 |

所有执行工具统一要求 `cwd` 为绝对路径，超时会杀整个进程树，输出超长截断并给确定性 JSON 结果。

### 7. 每日整理

`zb serve`（抢到默认端口的实例）可运行两个定时任务，**默认关闭**，在 `/review` 页开关：

- `integrate`（默认 07:30）：候选与已入库教训/候选做确定性去重（重复的记理由后拒绝，绝不自动入库），
  清理临时目录，归档过期计划文件。
- `tune`（默认 21:30）：规则引擎根据统计给出建议（只写建议文件，不直接改你的 agents/skills/全局文件），
  以及可选的语义候选审核。

默认零 Node、零模型、零 API key。可选的“采纳建议自动实现”只有配置了模型地址后才会运行。

### 8. 其他常用命令

| 命令 | 作用 |
| --- | --- |
| `zb memory compact` | 确定性清理 `MEMORY.md`（去重、标记退役、超长归档） |
| `zb template list\|show\|init <name>` | 内置模板：plan / probe / knowledge / memory |
| `zb agent list\|clone\|sync` | 管理 `~/.zcode/agents` 下固定模型的子代理副本 |
| `zb exp ...` | 实验循环（机械指标 → 保留/丢弃） |
| `zb audit stuck` | 只读检查卡在半路停下的会话 |
| `zb lint-assert` / `zb mutate` | 测试质量门：恒真断言检查与变异抽测 |
| `zb sensitive check` | 核对 `.zb/sensitive-paths.txt` 条目是否存在、格式是否合法 |
| `zb obs-report` | 观测报告：先读后改执行率、拦截率、计划与实现偏差 |
| `zb bridge adopt\|detach\|status` | http MCP 服务的 stdio 桥接（重试 + 缓存应答） |
| `zb opensync check\|sync\|push` | 内部仓同步到公开仓：脱敏扫描、测试、推送与远端核对 |
| `zb sync-push` / `sync-pull` / `sync-apply` | 通过 git 在多台机器间同步知识 changelog |
| `zb import-lessons` / `import-knowledge` / `verify` / `rebuild` / `migrate-data` | 导入、核对、重建、迁移数据目录 |
| `zb install` / `uninstall` / `doctor` | 注册 / 卸载 hook 与 MCP / 体检 |

---

## MCP 工具（13 个）

`zb serve` 暴露 13 个工具（可用 `--tools=a,b` 按实例裁剪；空值或 `all` = 全部）：

- **查询**：`lessons_query`、`knowledge_query`、`env_query`
- **检索**：`grep`、`glob`（封装 ripgrep；`rg` 不在 PATH 时可设 `ZB_RG`）
- **提交**：`lessons_submit`（写入候选队列待审）
- **执行**：`run_script`、`run_exec`、`net_fetch`
- **控制**：`wait`、`log`、`batch`
- **元数据**：`list_tags`（受控标签词表）

---

## 命令行速查

### 知识库

| 命令 | 作用 |
| --- | --- |
| `zb add <shard> <date> <摘要> <根因> <正确做法>` | 新增教训（自动编号；`--pending` 进待审队列） |
| `zb query --kind lesson\|knowledge --q "词" [--full]` | 全文检索 |
| `zb bump <handle>` | 教训命中计数 +1 |
| `zb edit --kind lesson\|knowledge ...` | 走统一写路径修改条目 |
| `zb remove --kind lesson\|knowledge <id> [--yes]` | 删除（changelog 保留全量快照可恢复） |
| `zb knowledge add ...` / `knowledge approve <id>` | 新增 / 终审知识条目 |
| `zb candidate list\|promote\|reject` | 候选审核队列 |
| `zb rebuild --data <D>` / `zb verify --data <D>` | 从 changelog 全量重建 / 五项对账 |

### Hook / 注入

| 命令 | 作用 |
| --- | --- |
| `zb inject` | SessionStart 钩子：注入知识（stdout 严格单行 JSON） |
| `zb guard` | PreToolUse 钩子：围栏规则（`deny` = 退出码 2） |
| `zb hint` | PostToolUse 钩子：工具报错时注入对应教训 |
| `zb posttool` / `zb steer` / `zb hook-stop` | 其余钩子入口（见 `zb help`） |
| `zb rule` | 管理围栏规则与路径白名单 |
| `zb statusbar install\|check\|remove` | 注入 / 检查 / 移除 ZCode 状态条 |

### 服务 / 界面

| 命令 | 作用 |
| --- | --- |
| `zb serve [--data D] [--port N] [--tools=a,b]` | 同进程提供 MCP stdio + HTTP 界面/API + 定时调度 |
| `zb ui [--data D]` | 打开 Web 界面（serve 未运行则临时拉起） |
| `zb analyze [--since D] [--until D] [--backfill]` | 用量聚合、错误聚类、会话体检 |
| `zb export-session <ref> [-o out.md] [--pdf]` | 导出会话为 Markdown / PDF |
| `zb ledger checkpoint\|resume` | 写 / 读项目续接点 |
| `zb trace ...` / `zb progress ...` | 需求-用例追踪 / 进度台账 |
| `zb opensync check\|sync\|push` | 公开仓脱敏检查、同步与推送 |

完整参数用 `zb help <命令>` 查看。

---

## 架构

```
ZCode 会话 ──SessionStart/PreToolUse/PostToolUse──> zb 钩子入口（inject/guard/hint/...）
ZCode MCP  ──stdio───────────────────────────────> zb serve ─┬─ MCP 工具（查询 / 执行 / wait / batch ...）
                                                             ├─ HTTP 界面与 API（127.0.0.1:7900）
                                                             └─ 定时调度（每日 analyze + 整理任务）
浏览器      ──http://127.0.0.1:7900───────────────> zb ui

数据层：zkb-index.db（摘要 + FTS + 计数）  zkb-content.db（正文）  changelog.jsonl（事件日志）
写入路径：CLI/界面 → PutEntry 事务（index + content 落库 → 追加 changelog）
```

---

## 配置

- 数据目录与端口：命令行 `--data` / `--port`；端口文件 `~/.zcode/zb.port`；写接口 token `~/.zcode/zb.token`。
- 每日整理任务：`/review` 页面或 `<数据目录>/ops/config.json`（两个任务默认关闭）。
- 可选模型（只用于“采纳建议自动实现”和语义候选审核）：在 `/review` 页配置，只写不回显；
  未配置时相关路径自动跳过，确定性引擎照常工作。
- 可选搜索 Key（Exa / Tavily）：`/review` 页「搜索 Key」；保存后只回显指纹。

---

## 隐私

- 知识、教训、用量和会话数据全部留在本机数据目录；没有遥测，没有云端同步。
- 可选的模型调用只有在你显式配置 `base_url` 和密钥后才会发生。
- `net_fetch` 和搜索 Key 均为按需启用。
- 仓库里的 `testdata/` 全部是合成样例，不含任何真实用户内容。

---

## 开发

```bash
go build ./...
go test ./...                  # 离线测试，不依赖真实用户环境
bash scripts/test.sh           # 增量测试（改动包 + 反向依赖闭包）
bash scripts/test.sh -a        # 全量测试
gofmt -l . && go vet ./...
```

目录结构：

```
cmd/zb/              CLI 入口（子命令分发）
internal/            35+ 内部包（parser/store/query/mcp/httpapi/guard/ops/statusbar/...）
internal/templates/assets/  内置模板（go:embed：plan/probe/knowledge/memory）
testdata/            合成测试夹具（不含真实数据）
scripts/             构建 / 部署 / 初始化 / 测试脚本（.sh + .cmd）
docs/                安装指南与功能说明
```

代码约定见 [CONTRIBUTING.md](CONTRIBUTING.md)。

---

## 协议

[MIT](LICENSE)
