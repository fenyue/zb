# zb — 本地知识库 / 错误集服务

[English](#english) | 简体中文

把 agent 会话中反复踩的坑、验证过的方案，沉淀成一个**本地、零 token、可检索**的知识库：
会话启动自动注入 top 教训，按需全文检索（FTS trigram，中文友好），MCP 工具直接查询，
浏览器里人审入库，每日用量与错误聚类分析。单 Go exe，纯 Go SQLite（零 cgo），
数据双库 + git 友好的 changelog，双机可同步。

> 设计前提：知识库是**本地数据**，不是云服务。没有遥测，没有上传，没有隐藏的
> 外部调用；所有数据都在你自己的数据根里，可随时 `rebuild` 或整目录备份。

## 特性

- **会话注入**：SessionStart hook 注入「top 教训 + 近 7 天新增 + 环境速查」，
  预算内截断；上下文压缩后只注入续接点指针，不重复灌知识。
- **按需检索**：MCP 三查询工具（lessons / knowledge / env）+ 本地 `grep`/`glob`，
  子代理也能用；FTS5 trigram 对中文子串友好。
- **写入单入口**：CLI / MCP 提交 → changelog（event-sourcing）→ 双库；任何崩溃
  可用 changelog 全量重建，写路径单事务。
- **Web UI**：`/kb` 知识库人审、`/usage` 用量与错误趋势、`/sessions` 会话、`/review`
  定时整理、`/settings` 统一设置；亮色科幻风，`?mock=1` 脱机预览。
- **Token 速度状态条**：ZCode 输入框下方的实时条——输出速率（tok/s）、当前会话
  用量、缓存命中率，可选五键样式；`zb statusbar install/remove/check` 注入宿主
  渲染层，样式与上下文设置在 `/settings#statusbar`（见下方截图）。
- **围栏（guard）**：PreToolUse hook 按内置 + 用户规则判 allow / ask / deny，
  项目外写入默认拦截、密钥内容写非 `secret/` 拒绝、命中留痕可审计。
- **每日整理**：纯 Go 确定性引擎（零模型、零 key）做 candidate 去重、错误聚类、
  规则建议；可选模型辅助审核/采纳，未配置 key 时自动跳过。
- **双机同步**：changelog 是文本事件日志，走 git 中转；`sync-push` / `sync-pull`
  按 entry 对账，冲突 fail-closed。

## 架构（三入口一进程）

```
ZCode 会话 ──SessionStart hook──> zb inject     独立短进程，fail-open，stdout 单行 JSON
ZCode MCP  ──stdio──────────────> zb serve ─┬─ MCP 工具（查询/检索/提交/执行）
                                            ├─ HTTP UI / API（127.0.0.1:7900）
                                            └─ scheduler（每日 analyze + ops 整理）
浏览器 ──────HTTP────────────────> zb ui     打开 Web UI（serve 未活则临时拉起）
```

- `zb inject`：会话启动注入；`zb hint` / `zb posttool` / `zb steer` / `zb hook-stop`
  是其余 hook 入口。
- `zb serve`：MCP stdio + HTTP 同进程；`--tools=<逗号白名单>` 可按实例裁剪工具面。
- `zb ui`：浏览器入口（端口文件与写接口 token 在 `~/.zcode/` 下）。

## 快速开始

### 下载即用（推荐）

1. 到 [Releases](https://github.com/fenyue/zb/releases/latest) 下载对应平台文件：

   | 平台 | 文件 |
   | --- | --- |
   | Windows x64 | `zb.exe` |
   | macOS Apple Silicon | `zb-darwin-arm64` |
   | macOS Intel | `zb-darwin-amd64` |
   | Linux x64 | `zb-linux-amd64` |

2. 放到任意目录；macOS / Linux 先 `chmod +x`。
3. 注册 hook + MCP 到 ZCode（读改写合并，幂等），然后体检：

   ```bash
   ./zb install
   ./zb doctor
   ```

   重启 ZCode 生效。`zb statusbar install` 可再装上输入框下方的速度状态条
   （需管理员权限写 ZCode 资源，见下方截图）。
4. 可选：导入已有的 md 知识库 / 教训库：

   ```bash
   ./zb import-lessons   --src <lessons目录>   --data <数据根>/db
   ./zb import-knowledge --src <knowledge目录> --data <数据根>/db
   ```

### 从源码构建（开发者）

```bash
git clone https://github.com/fenyue/zb.git && cd zb
bash scripts/build.sh          # Windows: scripts\build.cmd
./dist/zb install && ./dist/zb doctor
```

`install` 默认改写 `~/.zcode/cli/config.json`（可用 `--home` 指到临时目录做演练）；
`uninstall` 只移除本 exe 的注册，不影响其他工具；指向本 exe 的桥接条目会先
还原为原 http 条目。跨平台装机、双机同步、数据迁移
与卸载回滚的完整步骤见 [docs/SETUP.md](docs/SETUP.md)。

### 数据根

数据与二进制分离。`--data` 缺省解析：

- Windows：按字母序扫描 `D:`…`Z:`，取第一个存在 `<盘>:\.zcode_data`（数据根）的盘，
  取 `<盘>:\.zcode_data\db`；全不存在则 `~/.zcode_data/db`。
- macOS / Linux：`~/.zcode_data/db`。

数据根下除 `db/` 外还有 `backup/`（rebuild 留档）、`ledger/`（项目台账）、
`exec-stats.jsonl`（执行统计）等。首次使用自动创建。

### 构建产物

`scripts/build.sh` 产物在 `dist/`（gitignore，仅暂存）。exe 可放在任意位置，
但 hook/MCP 注册指向其绝对路径——换位置后重跑 `install` 即可，`install` 会清理
指向其他 `zb.exe` 路径的旧注册（防双注入）。

## CLI 速查

### 知识库

| 命令 | 作用 |
| --- | --- |
| `zb add <shard> <date> <摘要> <根因> <正确模式>` | 新增 lesson（自动编号） |
| `zb query --kind lesson\|knowledge --q "词" [--full]` | 全文检索 |
| `zb bump <handle>` | lesson 命中计数 +1 |
| `zb edit --kind lesson\|knowledge ...` | 更新条目字段（走单写入口） |
| `zb remove --kind lesson\|knowledge <id> [--yes]` | 删除（changelog 留全量快照可恢复） |
| `zb knowledge add ...` / `knowledge approve <id>` | 新增 / 终审 knowledge 候选 |
| `zb candidate list\|promote\|reject` | candidate 待审队列 |
| `zb rebuild --data <D>` | 从 changelog 全量重建（崩溃恢复） |
| `zb verify --data <D> [--lessons-src D] [--knowledge-src D]` | 五项对账 |

### Hook / 注入

| 命令 | 作用 |
| --- | --- |
| `zb inject` | SessionStart 注入（stdout 严格单行 JSON） |
| `zb guard` | PreToolUse 围栏（deny = exit 2） |
| `zb hint` | PostToolUse 报错时恰时注入教训 |
| `zb posttool` / `zb steer` / `zb hook-stop` | 其余 hook 入口（见 `zb help`） |
| `zb rule` | 围栏规则与路径白名单管理 |
| `zb opensync check` / `zb opensync push` | 把一个对外发布的仓库推到远端前做脱敏检查（密钥形态、词表、自定义模式；扫工作区与暂存区），再跑测试、提交已跟踪改动、按直连 / 代理 / ssh 换路推送并核对远端提交号；永不 force。配置见 `zb opensync` 用法说明，凭据只由程序加载 |
| `zb install` / `zb uninstall` / `zb doctor` | 注册 / 注销（指向本 exe 的桥接条目先还原） / 体检 |

### 服务 / UI

| 命令 | 作用 |
| --- | --- |
| `zb serve [--data D] [--port N] [--tools=a,b]` | MCP stdio + HTTP UI/API |
| `zb bridge [adopt\|detach <name> \| status]` | http MCP 的 stdio 桥接（连接重试 + 本地缓存回放；adopt 切换 / detach 还原） |
| `zb ui [--data D]` | 打开浏览器 UI |
| `zb analyze [--since D] [--until D] [--backfill]` | 用量聚合 + 错误聚类 + 会话体检 |
| `zb obs-report ...` | 观测报告（四指标 + 注入字节） |
| `zb export-session <ref> [-o out.md] [--pdf]` | 整会话导出 Markdown/PDF |
| `zb ledger checkpoint\|resume` | 项目续接点写 / 读 |
| `zb sync-push` / `zb sync-pull` / `sync-apply` | 双机 changelog 同步 |
| `zb migrate-data --from D --to D` | 数据根迁移（对账后拷贝） |
| `zb exp ...` | 实验循环（机械指标 → keep/discard） |
| `zb template list\|show\|init <name>` | 内置模板（plan / probe / knowledge / memory） |
| `zb agent list\|clone\|sync` | 子代理定义副本管理 |
| `zb memory compact` | 记忆索引确定性压缩 |

完整命令与参数：`zb help <command>`。

## MCP 工具

`zb serve` 暴露 9 个工具：

- 查询：`lessons_query`、`knowledge_query`、`env_query`
- 检索：`grep`、`glob`（包装 ripgrep；rg 缺失可设 `ZB_RG`）
- 提交：`lessons_submit`（落 candidate 待审，不直接入库）
- 执行：`run_script`（python/go 单文件探针，零 shell 转义）、`run_exec`（argv 直传）、
  `net_fetch`（直连→代理→镜像回退链）

`--tools=lessons_query,run_script` 可只暴露白名单；空值或 `all` = 全量。

## Web UI

`zb ui` 打开 `http://127.0.0.1:7900`：

- `/kb`：知识库浏览、检索、候选审核（promote / reject / dismiss）
- `/usage`：token 用量、缓存命中、按模型/项目分布、异常趋势
- `/sessions`：会话列表、耗时明细、导出
- `/review`：定时整理报告、建议采纳、设置浮窗
- `/settings`：定时任务 / Agent 密钥 / 搜索 Key / 状态条 / 围栏 / 界面 / 子代理

写接口按 `~/.zcode/zb.token` 校验；`?mock=1` 为纯前端脱机预览，不访问后端。

### 界面预览（用量 / 知识库为 `?mock=1` 演示数据；状态条为本机真实安装态）

**用量统计**（`/usage`）：按日/模型/项目分段的 token 用量、缓存占比、单日峰值、
窗口折算成本、闲时任务消耗——口径为「每行一次请求、input 已含 cache_read」，
真实增量按 `input − cache_read` 计：

![用量统计](docs/screenshots/usage.png)

**知识库**（`/kb`）：四分栏（待审候选 / 错误教训 / 知识方案 / 环境速查）+ 全文检索
（FTS trigram，中文子串友好），候选在此人审入库：

![知识库](docs/screenshots/kb.png)

**Token 速度状态条**（ZCode 输入框下方，实拍）：实时显示输出速率、上下文占用
（K + 百分比）、缓存命中率、本会话轮次与请求数；点击展开详情浮层——生成速度、
首字延迟、会话开始 / 末轮会话（开始 - 结束，进行中显示开始 -）/ 数据时刻（见浮层）：

![状态条实拍](docs/screenshots/statusbar-live.png)

`zb statusbar install` 注入宿主渲染层（写 ZCode 的 app.asar，需管理员权限；
`check` / `remove` 对应检查与卸载），样式与上下文设置在 `/settings#statusbar`：

![状态条设置页](docs/screenshots/statusbar.png)

## 围栏（guard）

`zb guard` 读 PreToolUse 的工具调用 JSON，按内置规则 + 用户规则输出：

- **deny**：项目外写入、密钥内容写非 `secret/`、未知 `/dev/*` 目标等；
- **ask**：项目外删除、无法静态核验的写操作等（ZCode 弹批准窗，无超时）；
- **allow**：白名单路径与会话内操作。

命中留痕在数据根 `guard-hits.jsonl`。规则可用 `zb rule` 增删；白名单条目建议由
用户本人添加（`zb rule allow add <path>`）。

## 计划文件检查（task）

`task/*.md` 计划文件可做机械对账，也可逐条重跑验收：

- `zb task check <任务文件> [--strict]`：只读检查计划文件的需求点格式、条目覆盖与
  常见副作用提示；退出码 0 无 FAIL，2 有 FAIL（加 `--strict` 时 WARN 也按 FAIL 计），
  1 参数或读取错误。
- `zb task verify <任务文件> [--only A1,A3] [--dir D] [--timeout 120s] [--tail 15]`：
  逐条重跑计划中「功能验收」的 auto 条目并比对期望；manual 条目列出待人工确认。
  退出码 0 无 FAIL/ERROR，2 有 FAIL/ERROR，1 用法错误、文件读不了、旧格式没有
  「功能验收」节、没有可重跑的 auto 条目或 `--only` 编号不存在。

## 配置

- 数据根与端口：CLI `--data` / `--port`；端口文件 `~/.zcode/zb.port`。
- ops 定时任务：`/review` 页或数据根 `ops/config.json`；两任务默认关闭。
- 模型（可选，仅「采纳建议自动实现」与 candidate 语义审核需要）：`/review` 页配置，
  只写不回显；未配置时相关路径自动跳过，确定性引擎照常工作。
- 搜索 Key（可选）：`/review` 页配置 Exa / Tavily，只回显指纹。

## 开发

```bash
go build ./...
go test ./...                  # 离线测试，零真实用户环境
bash scripts/test.sh           # 增量测试（改动包 + 反向依赖闭包）
bash scripts/test.sh -a        # 全量
gofmt -l . && go vet ./...
```

仓库布局：

```
cmd/zb/          CLI 入口（子命令分发）
internal/        20+ 内部包（parser/store/query/mcp/httpapi/guard/ops/...）
internal/templates/assets/  内置模板（go:embed：plan/probe/knowledge/memory）
testdata/        合成测试夹具（教训分片 + knowledge 条目，非真实数据）
scripts/         构建 / 安装 / 测试脚本（.sh + .cmd）
docs/            安装指南与功能说明
```

代码约定见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 隐私

- 所有知识、教训、用量与会话数据都留在本机数据根；无遥测、无云端同步。
- 可选的模型调用（candidate 审核 / 建议实现）只在你显式配置 `base_url` 与 key 后发生。
- `net_fetch` / 搜索 Key 等网络能力默认关闭或按需使用。
- 仓库内 `testdata/` 全部为合成的示例数据，不含任何真实用户内容。

## License

[MIT](LICENSE)

---

## English

zb is a local-first knowledge base and lessons service for agent sessions.
It injects top lessons at session start, serves full-text search over MCP,
records usage/error analytics, and provides a browser UI for human review —
all backed by pure-Go SQLite with an event-sourced `changelog.jsonl` that can
be synced across machines via git. No telemetry, no cloud, no external
runtime: one static binary.

Build with `bash scripts/build.sh` (or `scripts\build.cmd` on Windows),
register with `zb install`, and check `zb doctor`. See the Chinese sections
above for the full command reference.
