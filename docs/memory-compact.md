# MEMORY.md 索引压缩（zb memory compact）

ZCode 客户端把项目记忆索引 `~/.zcode/cli/memories/projects/<pid>/memory/MEMORY.md`
全文注入会话，且硬顶 **25,000 字符 / 200 行**，超限部分尾部静默截断。本功能把
索引做**确定性**压缩：不调模型、不依赖客户端内部实现、不删同目录单条记忆文件，
只重写索引本身（被移出的条目原文进同目录归档文件）。

代码：`internal/memory/compact.go`（规则）、`internal/memory/auto.go`（阈值与
自动触发面）、`cmd/zb/memory_cli.go`（CLI）、`cmd/zb/memory_hook.go`（hook 侧）、
`internal/ops/memcompact.go`（ops integrate 侧）。

## 命令用法

```
zb memory compact [--file <path>] [--target 24000] [--dry-run] [--json] [--home H]
```

- 无 `--file`：自动发现 `~/.zcode/cli/memories/projects/*/memory/MEMORY.md`。
  存在多个项目时按**当前工作目录**（含各级父目录）计算 ZCode 项目 pid 精确匹配，
  只处理当前项目；匹配不到才退化为逐个处理全部并附提示。
- `--target`：压缩后目标字符数（默认 24000 = 客户端硬顶 25,000 留 1,000 余量）。
- `--dry-run`：只输出报告，不写任何文件（含备份/归档）。
- `--json`：输出机器可读 `Report`（单文件为对象，多文件为数组）。
- `--home`：主目录（缺省 `~`；仅影响 `--file` 缺省时的自动发现）。

示例：

```
zb memory compact --dry-run --json      # 预演，看压缩前后与动作计数
zb memory compact                       # 实际压缩当前项目
zb memory compact --file path/to/MEMORY.md
```

## 压缩规则（按序执行，全部确定性）

1. **去重**：同一 `file.md` 在索引里出现多次 → 只留**最后一条**（更早的删除）。
2. **失效标记**：**仅标题内的显式退役括注**命中（`（已退役` / `（已废弃` / `（已删除` /
   `（已失效` / `（已被…取代`，或标题以这些词开头）→ 换成一行
   `- ~~标题~~（已退役，见 [file](file)）`（保留文件链接便于追溯）。
   正文/hook 提到「已删除」但标题正常的条目**不动**（实测 3 条命中里 2 条是有效摘要）。
3. **超长归档**：单条 hook 超过 **700** 字符（实测校准：200 会误归档 24 条有效摘要）
   → 原行全文追加进同目录 `archived-index-<YYYYMMDD>.md`，索引只留一行指针
   `- [标题](file.md) — 详见 archived-index-<date>.md`。
4. **按序补压**：以上规则后仍超 `--target` → 按行号从小到大（最旧优先）把非失效、
   非指针条目继续移入归档，直到达标或无可再移。
5. **其余行原样保留**：标题行/空行/归档节/解析不出的畸形行一律不动（fail-open）。

压缩结果幂等：对已压缩文件再跑一次 `changed=false`、逐字节不变。CRLF 文件在无
变更时逐字节还原（不因换行归一化成假变更）。

## 自动触发点（B3）

两处自动触发共用 `memory.CompactFileIfNeeded(path)`：

| 触发点 | 时机 | 阈值 | 失败处理 |
| --- | --- | --- | --- |
| SessionStart hook（`zb inject`） | 每次会话启动、输出注入 JSON 之前 | 字符 > **22000** 或 行数 > **180** | 只写 stderr 一行，注入输出与退出码不变（stdout 仍严格单行 JSON） |
| ops `integrate` 每日任务 | integrate 收尾（tmp 清理、guardBump 之后） | 同上 | 只记 runs note 与日志，任务仍 success |

- 触发阈值 22000 字符/180 行对齐 `doctor` 记忆体检口径（预警 21000/170，硬顶
  25000/200）；超过任一才压缩，目标 24000 字符。
- 两处都只处理**当前项目**：`zb inject` 从 `--dir`/cwd 逐级向上按 pid 匹配
  `~/.zcode/cli/memories/projects/<pid>/memory/MEMORY.md`；ops 用 `repo_dir`
  同上匹配。匹配不到 = 该项目没有记忆索引，直接跳过，绝不无差别压缩其他项目。
- 压缩后文件可能仍略高于触发线（目标 24000 > 触发 22000）：下次触发复查时
  `Compact` 无动作、`changed=false`，不会重复写盘/重复备份。

## STALE_FILE 副作用（重要）

压缩发生在**会话启动时**，而客户端在会话里缓存了 MEMORY.md 的读取状态。压缩改写
文件后，当前会话**首次**保存记忆（Write/Edit MEMORY.md）可能被客户端以
「文件已被修改 / STALE_FILE / modified since read」拒绝一次——重新读取（Read）
后重试即可，记忆内容不受影响。压缩只改索引，单条记忆文件不被触碰。

## 退出码（CLI）

| 码 | 含义 |
| --- | --- |
| 0 | 成功（含无需压缩） |
| 1 | IO 错误（读文件/写归档/写索引失败） |
| 2 | 参数或路径错误（未知子命令、非法 `--target`、显式 `--file` 不存在等） |
| 3 | 压缩后仍超 `--target`（已无可再移条目，需人工精简非条目内容） |

hook/ops 自动触发不使用上述退出码：hook 恒 exit 0（fail-open），ops 只影响
`runs.jsonl` 的 note，不改变任务结果。

## 备份与归档文件命名

- 备份：`MEMORY.md.bak-<YYYYMMDD-HHMMSS>`，与索引同目录；**仅在内容确有变更**
  时产生（写盘前把原文件整份复制）。
- 归档：`archived-index-<YYYYMMDD>.md`，与索引同目录；同一天多次压缩追加同一
  文件，完全相同的整行自动去重（重跑幂等）。
- 写盘顺序：先追加归档、再原子替换索引（同目录临时文件 + rename）。索引写失败
  时归档已就位，重跑不会重复追加。
