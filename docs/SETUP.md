# zb 跨平台使用指南（SETUP）

面向新机装机、双机同步、数据迁移与卸载回滚的操作手册。命令细节与参数
全集见 [README.md](../README.md)。数据权威在各机**数据根**（与 repo 分离），
repo 只放代码与构建暂存。

## ① 前置条件

- Go 1.26+（仅构建需要；运行只要 exe）
- ZCode 客户端（hook / MCP 的宿主）
- Windows 10/11、macOS 或 Linux；无需 cgo、无需 node/runtime

## ② Windows 新机装机

```bat
git clone <repo-url> zb
cd zb
scripts\build.cmd
```

`build.cmd` 只构建 Windows 目标，产物 `dist\zb.exe`。

部署到独立工具目录（推荐，使 repo 可随时删除/重克隆）：

```bat
mkdir D:\tools\zb
copy dist\zb.exe D:\tools\zb\
D:\tools\zb\zb.exe install
D:\tools\zb\zb.exe doctor
```

- `install` 读改写 `%USERPROFILE%\.zcode\cli\config.json`，注册 SessionStart /
  PreToolUse / PostToolUse / Stop 等 hook 与 MCP server，均指向 exe 绝对路径。
- 首次安装前会自动备份 `config.json.pre-install.bak`。
- 若之前装过其他位置的 `zb.exe`，`install` 会清理指向其他路径的旧注册（防双注入）。

数据根缺省解析：扫描 `D:`…`Z:`，取第一个存在 `<盘>:\.zcode_data` 的盘；
都不存在则 `%USERPROFILE%\.zcode_data`。要固定位置：

```bat
D:\tools\zb\zb.exe install --data D:\zb-data\db
```

## ③ macOS / Linux 新机装机

```bash
git clone <repo-url> zb && cd zb
bash scripts/build.sh          # 三平台产物进 dist/；本机目标即可
mkdir -p ~/tools/zb
cp dist/zb-darwin-arm64 ~/tools/zb/zb   # 按本机架构选产物名
chmod +x ~/tools/zb/zb
~/tools/zb/zb install
~/tools/zb/zb doctor
```

macOS 若从网络拷贝/下载 exe，先 `xattr -d com.apple.quarantine <exe>`；
`chmod +x` 必做（scp/zip 解压后常丢执行位）。

数据根缺省为 `~/.zcode_data/db`。

## ④ 验证安装

```bash
zb doctor
```

检查项（任一 FAIL 则 exit 1）：

- exe 路径与 hook/MCP 注册一致、无重复注册
- 数据根可写、双库可打开、changelog 尾行完整
- 围栏规则可加载、matcher 未漂移
- git 可用、模板/代理目录状态

`serve 未运行` 在 doctor 中可能显示警告（属正常：serve 由 ZCode 会话按需拉起）。

## ⑤ 首次使用：导入已有知识

若你已有 md 形式的 lessons / knowledge 目录：

```bash
zb import-lessons   --src /path/to/lessons   --data <数据根>/db
zb import-knowledge --src /path/to/knowledge --data <数据根>/db
zb verify --data <数据根>/db --lessons-src /path/to/lessons --knowledge-src /path/to/knowledge
```

`import-*` 是 fail-closed 对账：条目数、编号、counts.json（若存在）任一不符即
整体拒绝，不写半份数据。首次使用也可以完全不导入，直接从空库开始
（`zb add` / Web UI / MCP 提交）。

## ⑥ 用量历史回填

`zb analyze` 自动链只覆盖昨天与今天。新机/换数据根后跑一次：

```bash
zb analyze --backfill
```

起点自动取 ZCode 会话库最早数据日，幂等可重跑；同时建立耗时明细库
`zkb-latency.db`。

## ⑦ 双机同步（可选）

同步的是**知识库**（lessons/knowledge/env），不含用量统计（各机独立）。

```
# A 机（写库侧）
zb sync-push                    # 数据根 changelog → repo/data/changelog.jsonl
git add data/changelog.jsonl && git commit -m "chore(sync): changelog" && git push

# B 机
git pull
zb sync-pull                    # repo 副本 → 数据根 + 自动 sync-apply
```

规则：

- `sync-pull` 前置检查「本地 changelog 是 repo 副本的行前缀」——本地有未推送
  事件时拒绝覆盖（先 `sync-push` 或人工合并）。
- 按 entry 对账，只重放缺失/陈旧事件，幂等；重跑零变更。
- 冲突（同 kind+shard+ref 挂不同 entry_id、正文哈希不符）fail-closed：输出
  清单并 exit 1、零写入，须人工裁决。

## ⑧ 备份 / 恢复 / 迁移

- **备份**：直接拷数据根（`db/`、`backup/`、`ledger/`、`ops/`）即可；changelog 是
  权威事件日志，双库可由它重建。
- **恢复**：`zb rebuild --data <数据根>/db` —— 先校验 changelog 每一行，任一损坏
  即拒绝执行（现有库一字不动）；通过后旧库 rename 为 `*.bak-<时间戳>` 留档到
  `backup/`，再全量重放。
- **迁移到新盘**：`zb migrate-data --from <旧数据根>/db --to <新数据根>/db`
  （checkpoint 双库 → 拷三件套 → 计数对账，幂等）。迁移后重跑 `install --data`
  让注册指向新位置。

## ⑨ 卸载 / 回滚

```bash
zb uninstall        # 只移除本 exe 的 hook/MCP 注册，不影响其他工具
```

数据根不会自动删除；确认不再需要后手动删。若曾用 `zb cutover` 切换过旧 md
机制，可 `zb cutover --rollback` 还原（AGENTS.md 快照 + 目录归位）。

## ⑩ exa 连接桥接（可选）

ZCode 连 http MCP 的首个请求硬顶 5 秒且不重试，网络慢时容易超时，超时的会话
整场用不上该工具。`zb bridge adopt exa` 把 exa 条目改成由 zb 转发：连接阶段先
给 10 秒、不通再试一次给 20 秒（规则写死在代码里）；initialize / tools/list 用
本地缓存（`<db 目录的同级>/bridge/exa/cache.json`）应答，adopt 时联网预热一次
（失败只告警，首次会话仍会同步请求上游），刷新失败后后台按 30s/60s/120s 重试。
重试与失败留痕在同目录 `retry.jsonl`（密钥已脱敏）。

```bash
zb bridge adopt exa    # 切换（只动 exa 一个条目），重启 ZCode 生效
zb bridge status      # 查看桥接状态（单行 JSON）
zb bridge detach exa  # 还原为原 http 条目
```

切换/还原前会备份 `config.json.bridge.bak-<时间>`：**整份配置的副本，含明文
密钥**，滚动留 3 份，不需要时请手工删除。`zb uninstall` 也会先还原指向本 exe
的桥接条目；`zb doctor` 有「桥接入口」检查。已知局限：取消请求的通知不会映射
到上游（影响很小）；缓存无硬过期，工具清单可无限回放。**macOS 真机未验**。

## ⑪ 常见问题

**hook 不生效**：ZCode 只在启动时读配置——改完 `install`/`uninstall` 需重启
ZCode。`zb doctor` 可核对注册与 exe 路径是否一致。

**双份注入 / 两个 serve**：`install` 会清理指向其他 `zb.exe` 路径的旧注册；
若仍见双份，检查是否有手工添加的 hook 条目。

**端口被占**：`--port` 指定其他端口，或检查 `~/.zcode/zb.port` 与占用进程；
非默认端口的 serve 实例不参与定时任务（scheduler 只跟随默认端口 leader）。

**密钥/Key 在哪**：数据根 `ops/secret.json`（0600）；Web UI 只回显指纹，不提供
明文读取接口。

**测试是否碰真机数据**：`go test ./...` 全部使用临时目录与合成夹具；不会读写
你的真实数据根或 ZCode 数据库。
