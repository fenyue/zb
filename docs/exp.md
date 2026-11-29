# zb exp — 实验循环 CLI（autoresearch 替代，2026-11-28）

把「机械指标 → 计时/取中位数 → keep/discard 决策 → 落库 → 摘要/看板」做成
zb 本地 CLI，模型通过 MCP `run_exec` 调它即可完成优化循环，无需常驻 MCP 工具
（因此可关闭 autoresearch 插件，省 5 个工具位）。

## 快速开始

```bash
cd <git 仓库根>                 # 必须在 git 仓库内（根或其子目录）
zb exp init cache-loop --metric latency_ms --unit ms --direction lower
zb exp run --cmd "python bench.py" --repeat 3 --timeout 300
zb exp log --status discard --desc "baseline 建立"   # 第一个 run 只定 baseline
# ↑ 首个有主指标的 run 自动成为 baseline（参照原点）；baseline 自身不是
#   「改善」，紧跟 keep 必然被假 keep 拒绝。先看 baseline，改代码后再
#   run → keep。
zb exp status                    # 人类可读；--json 供模型解析
zb exp export --out tmp/exp.html # 自包含 HTML dashboard
zb exp reset --yes               # 删除当前会话与其 runs
```

`run` 前要求工作树干净（`git status --porcelain` 有输出即 exit 2）：keep 的
`git add -A` 与 discard 的 `git checkout -- .` 都是全仓副作用，脏树会卷入/
回滚无关改动。确需带脏运行加 `--allow-dirty`（该 run 落库标记
`dirty_worktree=1`，事后可分辨）。

benchmark 命令向 stdout/stderr 打印指标行（整行匹配）：

```
METRIC name=value          # value 支持小数/负号/科学计数（1.5e3）
```

## 六命令契约

| 命令 | 关键 flag | 行为 |
|---|---|---|
| `init <名称>` | `--metric`（必填）`--unit` `--direction lower\|higher` | 新建会话；记录 `.auto/measure.sh` 与 `.auto/checks.sh` 的 sha256 冻结指纹；首个有主指标的 run 自动成为 baseline |
| `run` | `--cmd`（必填）`--repeat N`（1..50，中位数）`--timeout 秒`（缺省 600）`--allow-dirty` `--json` | 执行 benchmark（Windows `cmd.exe /d /s /c` 原始命令行、其余 `sh -c`），解析 METRIC（拒绝 NaN/±Inf）；存在 `.auto/checks.sh` 时在 benchmark 后执行一次，结果以 `checks_exit` 指标落库；冻结指纹变化输出 `benchmark_drift: true`；工作树脏时 exit 2（`--allow-dirty` 放行并标记）；run 以 pending 落库；单流输出保留末 8MB（超出丢弃头部并提示） |
| `log` | `--status keep\|discard\|crash\|checks_failed` `--desc` `--metric X` `--asi JSON` | 假 keep 校验 → git 副作用 → 写回状态。`log` 必须对应最近一次 pending run。`--metric` 仅用于 run 未解析到主指标的补录；run 已有实测值时 exit 2（不覆写实测值）；NaN/±Inf 一律拒绝 |
| `status` | `--json` | 会话/baseline/best/最近 10 次/已试方向（asi.hypothesis）/plateau/doom_loop |
| `export` | `--out`（必填） | 自包含 HTML（内联 CSS + SVG 折线，零 JS、零外部依赖） |
| `reset` | `--yes`（必填） | 删除当前会话与其全部 runs |

公共 flag：`--dir`（仓库工作目录，缺省当前目录）、`--data`（数据目录，缺省运行时
数据根；台账库落 `<data>/ledger/<project-id>.db`）。

## 决策语义（不变量）

- **假 keep 拒绝**：keep 的主指标必须严格优于 best（`lower` 则更小、`higher`
  则更大）；best 未设时对 baseline 比较；两者皆空才无条件接受。不满足 exit 2，
  文案带 baseline/best/本次值。
- **baseline**：首个解析到主指标的 run（此后不变，作为参照原点）。
  **best**：已 keep 的最优值。
- **keep**：`git add -A`，有暂存变更才 `git commit -m "experiment: <desc>"` 并
  回填 commit_sha；工作树无变更时 keep 照记、不造空提交（提示一行）。add/commit
  任一步失败都执行 `git reset`（仅撤本次暂存，工作树改动保留）后 exit 2。
- **discard / crash / checks_failed**：先打印将被恢复的 tracked 路径
  （`git diff --name-only`），再执行 `git checkout -- .`；**绝不 `git clean`**
  （未跟踪文件一律保留）。git 失败给人工建议并 exit 2。
- **脏树保护**：`run` 前 `git status --porcelain` 有输出即 exit 2；`--allow-dirty`
  显式放行并把 `dirty_worktree=1` 记入该 run 的 metrics_json。
- **drift**：`.auto/measure.sh` / `.auto/checks.sh` 相对 init 冻结指纹发生
  变化（含新增/删除）即 `benchmark_drift: true`，keep 被拒绝（须恢复脚本或
  `zb exp init` 重开会话）。
- **pending 取代**：同一会话同时只有一个 pending run；再次 `run` 会把旧
  pending 置 `superseded`（非 log 可选状态，status 展示「已被取代」）。
- **checks**：checks 失败不阻断 run（指标照记），建议 `log --status
  checks_failed`。Windows 下执行 `checks.sh` 需要 bash 在 PATH。

## 数据模型（schema_version=3）

两表落项目台账库（`internal/ledger/exp.go` 单一 DDL 来源）：

```sql
exp_sessions(id, name, metric, unit, direction, repo_dir,
             baseline, best, measure_sha, checks_sha, created_at, ended_at)
exp_runs(id, session_id → exp_sessions.id ON DELETE CASCADE, run_no,
         status, metric, metrics_json, duration_ms, desc, asi_json,
         commit_sha, created_at)
```

- 迁移：`Open` 保证 `CREATE TABLE IF NOT EXISTS` 就位，`migrateSchema` 追加
  v2→v3 分支写版本键（幂等；v1 老库逐级升级）；版本高于本 exe 拒开。
- 写路径统一 `writeTx`（O_EXCL 锁 + 单事务 + 三备份轮转）；reset 显式删
  runs→session。DDL 的 `ON DELETE CASCADE` 是**声明性**的（未开
  `PRAGMA foreign_keys=ON`，实际不生效），级联删除由 `ResetExpSession`
  显式两表删除保证。

## 退出码

`0` 成功 / `2` 用法、状态机、假 keep、drift、脏树拒绝、`--metric` 覆写拒绝 /
`1` 内部错误或 benchmark 全部失败（此时 run 已记 pending，可 `log --status crash`）。

## 已知边界

- 单 CLI 进程假设：同一会话的并发 `run`/`log` 未做乐观锁（本机单模型循环场景）。
- `git checkout -- .` 只恢复工作树中 tracked 文件（恢复的是 index 版本）；
  keep 失败路径已自动 `git reset` 撤暂存，其余场景若人工 `git add` 过无关改动，
  仍需人工 `git reset`（zb exp 不代做，避免误伤）。
- 不加 MCP 工具：模型经 `run_exec` 调 CLI；不做 hook 自动注入/无人值守 cron。
- 围栏对 `zb exp run --cmd` 载荷按解释器内联脚本口径判定（写/删标记 ∧ 项目外
  绝对路径 → deny）；`export --out` 按写目标判定。
