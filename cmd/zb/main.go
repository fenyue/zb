// zb 是 ZCode 知识库/错误集本地服务的 CLI 入口（子命令集见 usage()）。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"zb/internal/agentdef"
	"zb/internal/analyze"
	"zb/internal/cliops"
	"zb/internal/dualdispatch"
	"zb/internal/guard"
	"zb/internal/httpapi"
	"zb/internal/importer"
	"zb/internal/inject"
	"zb/internal/latency"
	"zb/internal/ledger"
	"zb/internal/mcp"
	"zb/internal/mcpbridge"
	"zb/internal/ops"
	"zb/internal/parser"
	"zb/internal/paths"
	"zb/internal/query"
	"zb/internal/serve"
	"zb/internal/sessionexport"
	"zb/internal/stale"
	"zb/internal/statusbar"
	"zb/internal/steer"
	"zb/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "import-lessons":
		err = cmdImportLessons(os.Args[2:])
	case "import-knowledge":
		err = cmdImportKnowledge(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "inject":
		// SessionStart hook：进程级 fail-open（恒 exit 0，禁走 main 的
		// err→exit 1 路径，同 guard/hint 家族）——任何内部错误只 stderr
		// 一行 degraded 短注 + stdout 同构空 JSON，绝不干扰 ZCode 启动。
		runInjectSafe(os.Args[2:])
	case "guard":
		// PreToolUse 围栏：退出码契约严格（0=放行或 ask/2=deny，禁走
		// main 的 err→exit 1 路径），单独 os.Exit。
		os.Exit(cmdGuard(os.Args[2:]))
	case "hint":
		// PostToolUse 恰时注入（A8）：恒 exit 0（纯注入不阻断），禁走
		// main 的 err→exit 1 路径，单独 os.Exit。
		os.Exit(cmdHint(os.Args[2:]))
	case "steer":
		// hook 双事件（原独立 zsteer.exe，2026-10-09 并入）：PostToolUse 运行中
		// 插话恒 exit 0（引擎对 hook 非零 exit 会 throw），同 guard/hint 单独
		// os.Exit；UserPromptSubmit 命中本工具已注入行 exit 2=block（2026-10-18
		// 排水防重：stderr 即回合完成原因，零模型请求），其余路径仍恒 0。
		os.Exit(steer.Run(os.Args[2:], os.Stdin, os.Stdout))
	case "stale", "ctxguard":
		// 退役兼容空壳（2026-11-26：UserPromptSubmit 的缓存提醒 stale 与上
		// 下文守卫 ctxguard 移除，存量注册由 zb install 定点清理）。不变量：
		// 恒 exit 0、stdout 零字节、不读 stdin。exe 原位替换后、用户重启
		// ZCode 前，旧注册仍会孵化本子命令——落到 default「未知子命令」是
		// exit 2，而 UserPromptSubmit 上的 exit 2 = 直接拦下用户这一轮（零
		// 模型请求），重启前每条消息都会被拦。旧注册带的 --data/--threshold
		// 等实参不解析，照单静默。
		fmt.Fprintf(os.Stderr, "zb: %s 已退役，重启 ZCode 后自动清理注册\n", os.Args[1])
		os.Exit(0)
	case "posttool":
		// PostToolUse 五源合一（2026-11-02 hint+steer+stale 三合一起步，
		// 2026-12-02/12-10 并入双派提醒/敏感面提醒）：单进程顺序执行，聚合为
		// 单份 stdout JSON（每工具调用 3×125ms 孵化 → 1×125ms）；恒 0
		// fail-open，同 guard/hint/steer/stale 单独 os.Exit（posttool.go）。
		os.Exit(cmdPostTool(os.Args[2:]))
	case "lint-assert":
		// 测试门禁（批次 4，手动跑不进 hook）：恒真断言 lint。退出码
		// 契约 0=无命中/1=有命中/2=使用错误，禁走 main 的 err→exit 1。
		os.Exit(cmdLintAssert(os.Args[2:]))
	case "mutate":
		// 测试门禁（批次 4，手动跑不进 hook）：变异抽测。报告型命令
		// 恒 exit 0（逃逸率由人/CI 判读；仅 flag 错误 exit 2），单独
		// os.Exit；命令行显式触发的改写-恢复是其功能本身。
		os.Exit(cmdMutate(os.Args[2:]))
	case "obs-report":
		// 观测自动化（2026-11-04，全流程节点强化 2 周观测复用）：一键产出
		// 四指标+注入字节汇总。报告型命令恒 exit 0（hits 缺失 fail-open 只
		// 警告）；仅使用错误 exit 2、db 失败 fail-fast exit 1（cmd/zb/
		// obsreport.go 壳内自理退出码），单独 os.Exit 禁走 main 的 err 路径。
		os.Exit(cmdObsReport(os.Args[2:]))
	case "hook-stop":
		// Stop hook 自动续接点（2026-11-04）：回合结束判定最新提交是否已落
		// task/ 计划文件，未落则 stdout 单行 {"decision":"block",...} 请求
		// 续跑。恒 exit 0（熔断/异常/fail-open 全静默），单独 os.Exit 禁走
		// main 的 err→exit 1 路径。
		os.Exit(cmdHookStop(os.Args[2:]))
	case "rule":
		err = cmdRule(os.Args[2:])
	case "query":
		err = cmdQuery(os.Args[2:])
	case "rebuild":
		err = cmdRebuild(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "analyze":
		err = cmdAnalyze(os.Args[2:])
	case "ops-export":
		err = cmdOpsExport(os.Args[2:])
	case "review-candidates":
		err = cmdReviewCandidates(os.Args[2:])
	case "install":
		err = cmdInstall(os.Args[2:])
	case "uninstall":
		err = cmdUninstall(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "ui":
		err = cmdUI(os.Args[2:])
	case "statusbar":
		// ZCode 桌面客户端状态条 CLI（2026-11-24 M4）：check 纯检测；
		// install/remove 等长 asar 补丁，Program Files 无写权限时经
		// PowerShell Start-Process -Verb RunAs 提权重执行（非阻塞 Start +
		// 结果文件轮询）。UAC 弹窗只由用户手动发起——serve/hook 等自动
		// 路径绝不调用本命令（领域致命项 #2）；非 hook 链，错误走 main
		// 的 err→exit 1 中文报错。
		err = statusbar.Run(os.Args[2:])
	case "add":
		err = cmdAdd(os.Args[2:])
	case "remove":
		err = removeRun(os.Args[2:], os.Stdin, os.Stdout)
	case "edit":
		err = cmdEdit(os.Args[2:])
	case "tags":
		err = cmdTags(os.Args[2:])
	case "bump":
		err = cmdBump(os.Args[2:])
	case "candidate":
		err = cmdCandidate(os.Args[2:])
	case "knowledge":
		err = cmdKnowledge(os.Args[2:])
	case "env":
		// 跨项目环境/偏好事实 CLI（2026-11-18 kind=env 全链）：add/list/show/rm。
		err = cmdEnv(os.Args[2:])
	case "export-session":
		// 整会话导出 md/PDF（2026-10-21）：与已退役的 lessons 便携导出
		// 无关，ZCode 会话库只读（internal/sessionexport）。
		err = cmdExportSession(os.Args[2:])
	case "cutover":
		err = cmdCutover(os.Args[2:])
	case "sync-apply":
		err = cmdSyncApply(os.Args[2:])
	case "sync-push":
		err = cmdSyncPush(os.Args[2:])
	case "sync-pull":
		err = cmdSyncPull(os.Args[2:])
	case "migrate-data":
		err = cmdMigrateData(os.Args[2:])
	case "audit-sessions":
		// 宿主会话规范命名核查（2026-11-16）：host-subsessions.jsonl 按
		// session 聚合，列标题不含「子代理」的会话（恒 exit 0 报告非门禁）。
		err = cmdAuditSessions(os.Args[2:])
	case "ledger":
		// 项目台账 CLI（2026-11-16 REQ-001 db 化）：退出码契约 0/2/3/4
		// （internal/ledger/cli.go），自带 os.Exit 语义禁走 main 的 err→1。
		os.Exit(ledger.Run(os.Args[2:]))
	case "exp":
		// 实验循环 CLI（2026-11-28，autoresearch 插件替代）：退出码 0/2/1 由
		// cmd/zb/exp_cli.go 自理（状态机与假 keep 拒绝均 exit 2），单独 os.Exit
		// 禁走 main 的 err→exit 1 路径。
		os.Exit(cmdExp(os.Args[2:]))
	case "memory":
		// MEMORY.md 索引压缩（2026-11-28 记忆治理 B）：退出码语义 0/2/3/1
		// 由 cmd/zb/memory_cli.go 自理，同样单独 os.Exit。
		os.Exit(cmdMemory(os.Args[2:]))
	case "progress":
		// 进度台账 CLI（2026-11-28）：db 唯一事实源+证据门+AGENTS 标记块 sync，
		// 退出码 0/2/1 由 cmd/zb/progress_cli.go 自理，单独 os.Exit 禁走 main
		// 的 err→exit 1 路径（证据校验失败必须是 exit 2）。
		os.Exit(cmdProgress(os.Args[2:]))
	case "trace":
		// 需求-用例追踪 CLI（2026-12-24）：需求/用例/提交快照落项目台账库
		// （schema v4），run 失败必须 exit 2，退出码语义由 trace_cli.go 自理。
		os.Exit(cmdTrace(os.Args[2:]))
	case "template":
		// 内置模板库 CLI（2026-11-29）：plan/probe/knowledge/memory 四类骨架
		// 随 exe 分发（internal/templates embed），新建项目与 Mac 免依赖 repo 内
		// 模板文件；退出码 0/2/1 由 cmd/zb/template_cli.go 自理。
		os.Exit(cmdTemplate(os.Args[2:]))
	case "exec":
		// 执行面统计 CLI（2026-11-29 M5）：聚合 <data>/exec-stats.jsonl，
		// 退出码 0/2/1 由 cmd/zb/exec_cli.go 自理。
		os.Exit(cmdExec(os.Args[2:]))
	case "agent":
		// 子代理副本管理（2026-11-29）：list/clone/sync。退出码 0/2/1 由
		// cmd/zb/agent_cli.go 自理（clone 的 dst 已存在/model 非法必须 exit 2，
		// 禁走 main 的 err→exit 1 路径）。
		os.Exit(cmdAgent(os.Args[2:]))
	case "bridge":
		// 远程 HTTP MCP 桥接（2026-12-09）：无子命令=ZCode 按 config.json
		// 条目拉起的 stdio 桥接进程（stdout 只写 JSON-RPC 帧）；adopt/detach/
		// status 维护条目。退出码 0/1/2 由 cmdBridge 自理（未知子命令必须 2，
		// 禁走 main 的 err→exit 1 路径）。
		os.Exit(cmdBridge(os.Args[2:]))
	case "sensitive":
		// 敏感面清单自检（2026-12-10 D）：zb sensitive check 只读核对
		// .zb/sensitive-paths.txt（存在性/非法排除），不依赖数据根；退出码
		// 0/2/1 由 cmd/zb/sensitive_cli.go 自理，单独 os.Exit 禁走
		// main 的 err→exit 1 路径（有缺失必须是 exit 2）。
		os.Exit(cmdSensitive(os.Args[2:]))
	case "task":
		// 计划文件任务工具（2026-12-16 验收放行试行）：zb task check 只读
		// 对账任务文件（需求点覆盖/条目格式/悬空词与副作用）；退出码 0/2/1
		// 由 cmd/zb/task_cli.go 自理，单独 os.Exit 禁走 main 的 err→exit 1
		// 路径（有 FAIL 必须是 exit 2）。
		os.Exit(cmdTask(os.Args[2:], os.Stdout, os.Stderr))
	case "opensync":
		// 开源脱敏仓同步（2026-12-18）：check 只读扫描、sync 等价搬运、push 前置→
		// 检查→测试→提交→换路推送→核验；退出码由 cmd/zb/opensync.go 自理，单独
		// os.Exit 禁走 main 的 err→exit 1 路径（有命中必须是 exit 2）。
		os.Exit(cmdOpensync(os.Args[2:], os.Stdout, os.Stderr))
	case "audit":
		// 会话卡死只读探针（2026-12-18 固化 2026-12-06 python 探针判据）：
		// audit stuck 判 C1 末轮 step-start 滞留 / C2 后台停滞 + 错误签名
		// 死亡/恢复；退出码 0/2/1 由 cmd/zb/audit.go 自理，单独 os.Exit
		// 禁走 main 的 err→exit 1 路径（有卡死必须是 exit 2）。
		os.Exit(cmdAudit(os.Args[2:], os.Stdout, os.Stderr))
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `zb — ZCode 知识库/错误集本地服务（v%s）

用法:
  zb import-lessons --src <dir> --data <dir>       导入 lessons 分片 + counts.json（对账 fail-closed）
  zb import-knowledge --src <dir> --data <dir>     导入 knowledge 条目（INDEX.md 域/一句话映射）
  zb verify --data <dir> [--lessons-src D] [--knowledge-src D]
                                                   五项对账（计数/hash/计数一致/FTS 抽查/逐字节往返）
  zb inject [--data D] [--dir D] [--profile a,b] [--budget N]
                                                   SessionStart hook 注入（stdout 严格单行 JSON；
                                                   stdin source=compact 时注入 ledger 最新
                                                   checkpoint 全文，无 db 回落续接点指针短句）
  zb hook-stop                                     Stop hook（stdin 读 JSON；末段交付守卫双门
                                                   block 续跑≤3+ledger 缺口提醒；末尾自动采
                                                   机械态 checkpoint 入库（300s 节流+HEAD 强制，
                                                   fail-open 绝不影响判定）；任何异常=静默 exit 0）
  zb guard --data D --dir D                        PreToolUse 围栏 hook（stdin 读 JSON 的
                                                   tool_name/tool_input.command|file_path/cwd；
                                                   Bash/Write/Edit 受管：deny=exit 2+stderr，
                                                   项目外增删改=exit 0+stdout ask JSON，
                                                   解析失败一律放行）
  zb hint --data D                                 PostToolUse 恰时注入 hook（stdin 读 JSON 的
                                                   tool_response；guard-rules.json 的 hints
                                                   签名正则命中→stdout 单行
                                                   {"additionalContext":"..."}；恒 exit 0
                                                   纯注入不阻断，无命中/异常一律静默）
  zb steer [--db P] [--state P]                    hook 双事件（按 stdin hook_event_name
                                                   分流）：PostToolUse 读 session_input 排队
                                                   行按会话水位提前注入（「排队」前缀豁免，
                                                   恒 exit 0 静默 fail-open）；UserPromptSubmit
                                                   命中本工具已注入行 exit 2 拦截排水重复派发
                                                   （其余恒 0）；state 缺省=数据根 zsteer-state.json）
  zb posttool --data D                             PostToolUse 五合一 hook（steer 排水检查+hint
                                                   恰时注入+stale 闲时轨+双派提醒+敏感面
                                                   提醒单进程顺序执行，
                                                   非空 additionalContext 以空行聚合成单行 JSON；
                                                   恒 exit 0 静默 fail-open）
  zb sensitive check [--dir D] [--json]            敏感面清单只读自检（2026-12-10）：逐条核对
                                                   .zb/sensitive-paths.txt 正向条目是否存在、
                                                   报告非法排除条目（! 开头，仅支持 !<目录>/
                                                   与 !*<后缀>）；不写留痕、不调用 git；
                                                   退出码 0=全通过 2=有 FAIL/WARN/清单缺失
                                                   1=内部错误
  zb task check <任务文件> [--strict]                计划文件对账：需求点覆盖、条目格式、悬空词与副作用（只读）
  zb task verify <任务文件> [--only A1,A3] [--dir D] [--timeout 120s] [--tail 15]
                                                   逐条重跑功能验收的 auto 条目并比对期望；
                                                   manual 条目列出待人工确认
  zb lint-assert <目录或 _test.go 文件...>          测试门禁：go/ast 扫测试代码恒真断言
                                                   （x==x/x!=x 恒等比较+if/for 条件恒
                                                   true/false）；0=无命中 1=有命中
                                                   2=使用错误
  zb mutate [--n 10] [--pkgs P1,P2] [--seed N]     变异抽测：git diff 改动行含比较运算符
                                                   逐点翻转→go test -count=1→即时恢复
                                                   （信号兜底+退出校验无新脏文件）；
                                                   报告型恒 exit 0，逃逸率人/CI 判读
  zb query --kind lesson|knowledge|env --q "词" [--data D] [--full]
                                                   FTS trigram（>=3 rune）/ LIKE（<3 rune）检索
  zb env add <标题> <正文> [--tags win,any] [--data D]
                                                   新增环境/偏好事实（tags=消费侧平台 win/mac/any；
                                                   密钥形态拒绝入库）
  zb env list / show <handle> / rm <handle 参数同 zb remove>
                                                   环境条目列表/全文/删除
  zb rule list [--data D]                           围栏规则清单（内置七规则+用户规则+每规则
                                                   命中数聚合；用户规则文件未创建时零写副作用，
                                                   仅提示 add 时自动创建）
  zb rule add <deny|ask> <bash|write|edit|any> <pattern> <reason>
                        [--lesson N] [--data D]     新增用户正则规则（U-NNN 自增；pattern 正则
                                                   预校验非法即拒；原子写）
  zb rule enable|disable <R-*|U-*> [--data D]       启停规则（内置改 overrides 开关，用户改
                                                   enabled；内置规则只可关不可删）
  zb rule remove <U-*> [--data D]                   删除用户规则（内置规则请用 disable）
  zb rule allow add|remove|list <path> [--data D]   allow_paths 白名单（目录=路径尾接 \ 或 /），
                                                   豁免 R-write/R-del 拦截；其它 deny 组不受影响；
                                                   条目可写 2>/path 形态（按语义目标登记），
                                                   含 > 须加引号否则被 shell 当重定向吞掉；
                                                   条目由用户本人添加（会话临时白名单已移除）
  zb audit-sessions [--days N] [--data D]          宿主会话核查：host-subsessions.jsonl 按 session
                                                   聚合，列出标题不含「子代理」的未按规范
                                                   命名会话（N 会话，M 未按规范命名；恒 exit 0）
  zb audit stuck [--days N] [--stale-h H] [--db P] [--json]
                                                   会话卡死只读探针：C1=末轮 step-start
                                                   滞留超阈 / C2=末 4 条 part 存在后台标记
                                                   （Bash run_in_background 或 TaskOutput）
                                                   且最新 part 超阈；附近 --days（默认 7）
                                                   天 model_usage 错误签名 top15（错误后
                                                   30 分钟内同会话有 completed=恢复，否则
                                                   =死亡）；退出码 0=无卡死 2=有卡死 1=运行
                                                   错误
  zb rebuild --data <dir>                          从 changelog.jsonl 全量重建双库
  zb serve [--data D] [--port N] [--port-file P] [--schedule HH:MM]
                                                   MCP stdio 双工具 + HTTP UI/API（只读；
                                                   stdout 只走协议，日志在 stderr，stdin EOF 退出）
                                                   --schedule=每日 analyze 兜底触发时刻
                                                   （本地时区，缺省 08:30，空串=禁用；错过
                                                   且当日无日报则启动时补跑）
  zb analyze [--since D] [--until D] [--zcode-db P] [--data D] [--cluster-min N]
                                                   用量聚合+幻影判别+会话体检+错误签名聚类
                                                   （ZCode 库只读，缺省窗口=昨天全天，本地时区；
                                                   until 排他；cluster-min=入簇阈值，缺省 3）
  zb ops-export --out <file> [--since RFC3339] [--zcode-db P]
                                                   定时整理任务增量导出：since 后新会话
                                                   +每日汇总 JSON（agent 输入；只读）
  zb export-session <ref> [-o out.md] [--pdf] [--list] [--rounds N]
                     [--zcode-db P] [--browser B] [--tool-output-limit N] [--no-reasoning]
                                                   整会话导出 Markdown/可选 PDF（ref=id 前缀
                                                   或标题子串；--list 列最近 20 条；--rounds N
                                                   只导最近 N 个用户轮 0=全部；工具输出
                                                   截 N 字符缺省 2000，0=不限；PDF 需本机
                                                   Edge/Chrome；ZCode 库只读）
  zb review-candidates [--data D]                  打印未处理 candidate 材料包（零 LLM，
                                                   供 agent 消费提炼后经 /kb 页或 zb add 入库）
  zb install [--home H] [--data D]                 注册 hook+MCP 到 ~/.zcode/cli/config.json
                                                   （读-改-写合并，幂等；路径全绝对）
  zb uninstall [--home H]                          移除本 exe 的 hook/MCP 注册（保留他人的）
  zb doctor [--home H] [--data D]                  体检（PASS/FAIL/SKIP+总结，任一 FAIL exit 1）
  zb bridge adopt <name> [--home H] [--data D]     远程 HTTP MCP 桥接（2026-12-09）：把
                                                   mcp.servers.<name> 从 http 切为 stdio
                                                   （command=本 exe，本地应答 initialize/ping，
                                                   上游连接 10s→20s 退避重试；密钥仍只存
                                                   config.json；重启 ZCode 生效）
  zb bridge detach <name> [--home H]               还原 adopt 前的条目（含全部原始键）
  zb bridge status [name] [--home H] [--data D]    打印各 server 桥接状态（单行 JSON：
                                                   bridged/direct/absent）
  zb bridge [--data D] --name <name>               stdio 桥接进程（ZCode 按条目拉起；stdout
                                                   只写 JSON-RPC 帧，日志走 stderr）
  zb ui [--data D] [--port-file P]                 开浏览器访问 Web UI（serve 未活则临时拉起，
                                                   Ctrl-C 退出并停止临时 serve）
  zb statusbar check|install|remove [--asar P] [--dataroot P] [--port N]
                                                   ZCode 桌面客户端状态条 asar 注入：
                                                   check 纯检测打印 JSON 三态；
                                                   install/remove 等长补丁，无写权限
                                                   时经 PowerShell UAC 提权重执行
                                                   （只由用户手动发起）
  zb add <shard> <date> <summary> <root_cause> <fix> [--data D]
                                                   新增 lesson（自动分配编号，走 PutEntry 写路径）
  zb add ... [--tags slug1,slug2] [--basic]        受控标签（空=通用恒注入；zb tags 查词表）/
                                                   基础席标志（注入排序第一键）
  zb tags [--data D]                               列出受控标签词表（slug/中文名/类别）
  zb bump <handle> [--data D]                      lesson 命中计数 +1（last_hit=今天，记 changelog）
  zb bump <shard> <ref> [--data D]                 兼容旧形态；同 (shard,ref) 多条时失败并列候选
                                                   （<handle>=zb query 输出的 handle=，推荐）
  zb remove --kind lesson|knowledge (--handle H | --id N | --ids 1,2,3) [--data D] [--yes]
                                                   删除条目：先打印全量清单（id/分片/日期/
                                                   标题摘要）再交互 y/N 确认；--yes 跳过确认
                                                   仅脚本用；changelog 记 delete 事件（带全量
                                                   快照，可手工恢复）；--handle 推荐（rebuild
                                                   不漂移），--id/--ids 为 legacy 数字口径
  zb edit --kind lesson|knowledge (--handle H | --id N) [--title T] [--summary S] [--body-file F]
                        [--tags X | --tags-clear] [--shard S] [--data D]
                                                   更新条目字段（未给的 flag 保持原值；--shard
                                                   迁移分片：lesson 须在白名单，knowledge 非空
                                                   即可；走 PutEntry 写路径，changelog 记 update
                                                   事件，内容全同则 noop 零写入。--tags 三态：非空=
                                                   受控校验后更新，缺省/空串=保持原值，清空
                                                   走 --tags-clear；两者互斥。--handle 推荐
                                                   （rebuild 不漂移），--id 为 legacy 数字口径）
  zb candidate list [--status candidate|promoted|rejected|dismissed|""]
                        [--limit N] [--data D]      列出候选（表格：id/status/计数/最近出现/
                                                   摘要/决策留痕；缺省 status=candidate）
  zb candidate promote --shard S --summary T --root-cause T --fix T <id>
                        [--date D] [--note "证据摘要"] [--data D]
                                                   候选入库 lessons（自动编号；status→promoted；
                                                   仅 candidate 状态可入库，重复执行报错；
                                                   注意 flags 在前、id 在末位）
  zb candidate reject --reason "理由" <id> [--data D]
                                                   候选拒绝（status→rejected+理由留痕；
                                                   仅 candidate 状态可拒绝）
  zb knowledge add [--summary T] [--aliases a,b] [--body T | --body-file F]
                        [--data D] [--pending] <shard> [<ref>] <title>
                                                   新增 knowledge 条目（ref 冲突报错不覆盖；
                                                   正文支持多行 markdown；--pending 提交
                                                   待审候选，ref 可省略（采纳时自动编号
                                                   kb-<n>），两段 <shard> <title> 即合法）
  zb cutover [--home H] [--data D] [--yes]         旧机制切换（三重防：预检库健康+install
                                                   状态+--yes；缺省 dry-run 零改动；
                                                   加 --rollback 回滚最近一次 cutover）
  zb sync-apply [--data D]                         双机同步：git pull 后重放 changelog 中
                                                   本地库缺失/陈旧的事件（先全量对账后
                                                   整体应用；冲突 fail-closed 清单+exit 1）
  zb sync-push [--repo R] [--data D]               数据根 changelog → repo/data/ 中转
                                                   副本（随后 git add/commit/push 由
                                                   用户执行；repo 缺省=exe 所在目录
                                                   向上的 git 根）
  zb sync-pull [--repo R] [--data D]               repo/data/ 副本 → 数据根 + 自动
                                                   sync-apply（本地含未推送事件时
                                                   fail-closed 拒绝覆盖）
  zb migrate-data --from <旧目录> [--to <新目录>]  数据根迁移：checkpoint 双库 → 拷
                                                   三件套 → 新位置计数对账（幂等；
                                                   --to 缺省=新默认数据根）

--data 缺省 = <数据根>/db：Windows 按字母序取第一个存在的非系统盘（D:\\ 到
Z:\\）→ <盘>:\\.zcode_data\\db，全不存在则 ~/.zcode_data/db；macOS/Linux 为
~/.zcode_data/db。数据根下另有 backup/（rebuild 留档）。旧「exe 同级 data/」
请用 zb migrate-data 迁移。
  zb ledger add-req|add-bug|update|note|list|show|export|migrate|projects|doctor|restore
                                                   项目台账 CLI（2026-11-16 db 化，每项目一库
                                                   <data>/ledger/<project-id>.db；形态与退出码
                                                   0/2/3/4 见 zb ledger 无参帮助；migrate=
                                                   LEDGER.md 迁移，幂等+解析守卫）
  zb opensync check|sync|push|recon [--config P] [--json]   开源脱敏仓检查、等价同步、推送与只读对账（check 只读扫描
                                                   工作区+暂存区；sync 按导出边界搬运内部仓
                                                   提交范围并可落地；push 前置→检查→测试→
                                                   可选提交→换路推送→核验；无参打印用法并 exit 2，
                                                   退出码见 zb opensync 帮助）
  zb exp init|run|log|status|export|reset          实验循环 CLI（2026-11-28，autoresearch
                                                   替代：METRIC 机械指标+repeat 中位数+
                                                   keep/discard 状态机+keep 自动 commit+
                                                   discard 恢复工作树+自包含 HTML dashboard；
                                                   契约与退出码见 zb exp 无参帮助）
  zb memory compact [--file P] [--target 24000] [--dry-run] [--json] [--home H]
                                                   MEMORY.md 索引确定性压缩（同 file 去重/
                                                   失效留一行标记/超长归档/按序补压；
                                                   原子写+备份；退出码 0=成功含无需压缩
                                                   2=参数错 3=仍超目标 1=IO 错）
  zb progress add --status doing|done|blocked|claimed [--slug S] [--commit SHA]
                  [--task PATH] [--summary TEXT] [--date YYYY-MM-DD] [--dir D]
                                                   进度台账写入（db 唯一事实源；done 必须
                                                   真实 --commit、--task 必须存在，否则
                                                   exit 2 不写库；claimed=无法机验声明）
  zb progress list [--status S] [--limit 20] [--json] [--dir D]
                                                   当前状态列表（同 slug 取最新，日期倒序）
  zb progress show <slug> [--json] [--dir D]       单条进度详情
  zb progress sync [--file P] [--dry-run] [--dir D]
                                                   渲染最新 8 条进 AGENTS.md 的
                                                   <!-- zb-progress:begin/end --> 标记块
                                                   （只改标记之间，重复 sync 逐字节相等）
  zb trace add-req|add-test|update-test|run|list|show|timeline|at|status|snapshot|export
                                                   需求-用例追踪（项目台账库 schema v4：
                                                   REQ 需求表 + TC 用例表 + 每次提交状态快照；
                                                   run 执行 auto 用例，失败 exit 2）
  zb template list|show <name>|init <name> [--dir <root>] [--force]
                                                   内置模板库（plan/probe/knowledge/
                                                   memory 随 exe 走；init 落盘，目标
                                                   已存在默认 exit 2，--force 覆盖）
  zb exec stats [--since 7d|24h|all] [--data D]    run_script 执行统计聚合
                                                   （exec-stats.jsonl：总数/class
                                                   倒序/lang/失败率；坏行跳过计数）
  zb agent list [--home H]                         列 agents 目录（NAME BASE MODEL
                                                   THOUGHT；BASE 非空=对比副本）
  zb agent clone <src> <dst> --model <provider/model> --thought <level>
                 [--force] [--home H]
                                                   生成固定模型视角的对比副本（frontmatter
                                                   写 name/base+源其余键+model/
                                                   thoughtLevel，正文逐字节照抄源；
                                                   model 必须存在于 provider_config.json，
                                                   否则 exit 2 列可用组合；dst 已存在无
                                                   --force exit 2）
  zb agent sync [--home H] [--dry-run]             副本正文/其余 frontmatter 从源同步
                                                   （保留 name/base/model/thoughtLevel，
                                                   幂等；变化备份到
                                                   agents/backup-sync-<ts>/ 保留最近 3 个；
                                                   clone/sync 后重启 ZCode 生效）
`, serve.Version)
}

// dataFlag 构造通用 --data flag（缺省=数据根 db/ 子目录，运行时解析：
// Windows 首个存在的非系统盘 → <盘>:\.zcode_data\db；否则 ~/.zcode_data\db）。
func dataFlag(fs *flag.FlagSet) *string {
	return fs.String("data", defaultDataDir(), "数据目录（zkb-index.db/zkb-content.db/changelog.jsonl 所在）")
}

func defaultDataDir() string { return paths.DBDir() }

func mustOpen(dataDir string) (*store.Store, error) {
	s, err := store.Open(dataDir)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func cmdImportLessons(args []string) error {
	fs := flag.NewFlagSet("import-lessons", flag.ExitOnError)
	src := fs.String("src", "", "lessons 源目录（含 6 分片 md + counts.json）")
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" {
		return fmt.Errorf("--src 必填")
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	stats, err := importer.ImportLessons(s, *src, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("import-lessons 完成: 新增 %d 更新 %d 无变化 %d\n", stats.Adds, stats.Updates, stats.Noops)
	return nil
}

func cmdImportKnowledge(args []string) error {
	fs := flag.NewFlagSet("import-knowledge", flag.ExitOnError)
	src := fs.String("src", "", "knowledge 源目录（含条目 md + INDEX.md）")
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *src == "" {
		return fmt.Errorf("--src 必填")
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	stats, err := importer.ImportKnowledge(s, *src)
	if err != nil {
		return err
	}
	fmt.Printf("import-knowledge 完成: 新增 %d 更新 %d 无变化 %d\n", stats.Adds, stats.Updates, stats.Noops)
	return nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	data := dataFlag(fs)
	lessonsSrc := fs.String("lessons-src", "", "lessons 源目录（启用 ③ 深度对账 + ⑤ lessons 往返）")
	knowledgeSrc := fs.String("knowledge-src", "", "knowledge 源目录（启用 ⑤ knowledge 全文往返）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	result, err := importer.Verify(s, *lessonsSrc, *knowledgeSrc)
	if result != nil {
		for _, line := range result.Lines {
			fmt.Println(line)
		}
	}
	if err != nil {
		return err
	}
	fmt.Println("VERIFY PASS")
	return nil
}

// injectFn inject 核心实现的注入点（默认 cmdInject；测试注 panic 实现验证
// 进程级兜底——guardRun 的 analyzeFn 同款形态）。
type injectFn func(args []string) error

// runInjectSafe 是 inject 的进程级 fail-open 壳（修复 1）：cmdInject 任何
// 错误（Store 打不开/DetectProfile 读错误/内部异常等）只 stderr 一行短注，
// stdout 输出与成功路径同构的安全空 JSON（单行 {"additionalContext":""}），
// 恒正常返回（main 自然 exit 0）——SessionStart hook 不得以非零退出干扰
// ZCode 启动。
func runInjectSafe(args []string) {
	runInjectSafeWith(args, cmdInject)
}

// runInjectSafeWith 同 runInjectSafe，核心实现可注入。panic 同兜
// （2026-11-26）：inject 曾是 hook 家族唯一没有 recover 的入口——不兜时
// Go 运行时以 exit 2 退出，而 ZCode 把 exit 2 定义为阻断（zcode.cjs：非
// PreToolUse/PermissionRequest/Stop 事件的 exit 2 落 {continue:false}），
// 一个内部 panic 就能挡死会话启动。输出契约不变：cmdInject 只在 return
// nil 前写一次 stdout，panic 路径 stdout 必空，壳补写与错误路径同形态的
// 单行空 JSON（不新造第二种输出）。只兜本 goroutine——cmdInject 起的
// goroutine（readHookStdin）只做 IO，无 panic 面。
//
// panic 时 stderr 在 degraded 行之后附截断的调试栈（truncateStack，≤2KB）：
// hook 的 stderr 平时看不到，线上只剩一行 panic 值无从定根因。stdout 契约
// 不变——堆栈只走 stderr，stdout 仍恒单行空 JSON、进程恒 exit 0。
func runInjectSafeWith(args []string, fn injectFn) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "zb inject degraded: panic: %s\n",
				strings.ReplaceAll(fmt.Sprint(r), "\n", " "))
			io.WriteString(os.Stderr, truncateStack(debug.Stack(), injectPanicStackMax))
			fmt.Println(`{"additionalContext":""}`)
		}
	}()
	if err := fn(args); err != nil {
		fmt.Fprintf(os.Stderr, "zb inject degraded: %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		fmt.Println(`{"additionalContext":""}`)
	}
}

// injectPanicStackMax 是 panic 兜底写入 stderr 的堆栈字节上限：深递归/
// 长调用链的 debug.Stack() 可达数十 KB，hook stderr 留存面承载不起。
const injectPanicStackMax = 2 << 10 // 2KB

// injectPanicStackTruncated 是堆栈确被截断时补在末尾的标记行（不计入上限）。
const injectPanicStackTruncated = "zb inject degraded: stack truncated (2KB)\n"

// truncateStack 把 debug.Stack() 截到不超过 max 字节：优先在换行处断开
// （栈帧行保持完整可读）；窗内无换行可依时退到 UTF-8 边界（路径含多
// 字节字符时不切半个字）。未超限原样返回。
func truncateStack(stack []byte, max int) string {
	if len(stack) <= max {
		return string(stack)
	}
	head := string(stack[:max])
	if i := strings.LastIndexByte(head, '\n'); i > 0 {
		head = head[:i+1]
	} else {
		head = strings.ToValidUTF8(head, "")
	}
	return head + injectPanicStackTruncated
}

func cmdInject(args []string) error {
	// ContinueOnError+Discard：ExitOnError 会在参数非法时直接 os.Exit(2)，
	// 绕过 runInjectSafe 的恒 exit 0 兜底（hook 家族同款防噪声形态）。
	fs := flag.NewFlagSet("inject", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	data := dataFlag(fs)
	dir := fs.String("dir", "", "项目目录（profile 检测起点，缺省=cwd）")
	profile := fs.String("profile", "", "显式 profile（逗号分隔，给则跳过 AGENTS.md 检测）")
	budget := fs.Int("budget", inject.DefaultBudget, "注入文本 UTF-8 字节预算")
	if err := fs.Parse(args); err != nil {
		return err
	}

	start := *dir
	if start == "" {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		start = wd
	}
	// B3 记忆索引自动压缩（2026-11-28）：注入前把当前项目 MEMORY.md 压到
	// 客户端硬顶以内（超 TriggerChars/TriggerLines 才动）。fail-open：错误
	// 只落 stderr 一行，注入输出与退出码不变（stdout 仍严格单行 JSON）；
	// pid 匹配不到=不是有记忆索引的项目，不处理（避免误压其他项目）。
	compactMemoryIndexFailOpen(start)
	// SessionStart 压缩源减量（2026-11-04，领域致命项 6）：压缩后客户端以
	// source=compact 重跑本 hook——只注入续接点短文，跳过 lessons/knowledge
	// 块（否则每压缩一次就重复灌一遍）。stdin 缺失/非管道/非 JSON 一律回退
	// 现有 start 语义（fail-open）。M2 续接链升级（2026-11-16）：compact 时
	// 先尽力落一条机械 checkpoint，再优先注入台账库最新续接点全文（db 不
	// 存在/失败回落 CompactPointer 文件指针——严禁为注入新建 db）。
	stdinRaw := readHookStdin(os.Stdin)
	if inject.SessionStartSource(stdinRaw) == "compact" {
		msg := inject.CompactCheckpoint(*data, start, inject.SessionStartSessionID(stdinRaw), os.Stderr)
		out, err := json.Marshal(struct {
			AdditionalContext string `json:"additionalContext"`
		}{msg})
		if err != nil {
			return err
		}
		fmt.Println(string(out))
		return nil
	}
	shards := inject.ParseExplicitProfile(*profile)
	if len(shards) == 0 {
		var err error
		shards, err = inject.DetectProfile(start)
		if err != nil {
			return err
		}
	}

	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	// 项目标签：每次会话实时探测（不落库，2026-09-13 定案）∪ 平台标签；
	// 探测 IO 异常 fail-open 降级为仅平台标签（stdout 严格单行 JSON 契约）。
	projectTags := inject.LiveProjectTags(start)
	text, _, err := inject.BuildInjection(s, shards, projectTags, *budget, time.Now())
	if err != nil {
		return err
	}
	// 语言速查节注入（2026-11-16，恰时注入）：按项目 zb-profile 声明标签
	// （shards，DetectProfile 原始词——LiveProjectTags 是 kb 类型探测不同源）
	// 追加 AGENTS-REF.md 对应节（cpp/go/rust/python/shell/powershell 映射，其余
	// 标签不映射）。fail-open：home 解析失败/文件/节缺失/解析异常静默不追加。
	if home, herr := os.UserHomeDir(); herr == nil {
		if lt := inject.LanguageTail(home, shards); lt != "" {
			text += "\n" + lt
		}
	}
	// B4 进度段注入（2026-11-02）：text 之后追加项目 task/ 最新计划文件的
	// 进度段尾部（长会话/压缩恢复后「做到哪」失忆的兜底）。fail-open：从
	// start 向上找最近含 task/ 的祖先（cwd 在项目子目录手动跑也命中），
	// 找不到/读失败/无进度段一律静默不追加（15 行/1500B 上限防挤占预算）。
	if taskDir := nearestTaskDir(start); taskDir != "" {
		if prog := inject.ProgressTail(taskDir, 15, 1500); prog != "" {
			text += "\n" + prog
		}
	}
	// M2 续接点尾段（2026-11-16 读路径 2）：进度段之后追加台账库最新续接点
	// ≤5 行（ts+head8+叙事首行+计划文件名）。db 文件存在才读（绝不新建），
	// 坏库/查无/失败零追加——Mac 空 db 场景纯文件形态照常（fail-open）。
	if cp := inject.LatestForInject(*data, start); cp != nil {
		if tail := inject.CheckpointTail(cp); tail != "" {
			text += "\n" + tail
		}
	}
	// 进度台账表注入（2026-11-28 M3）：db 唯一事实源的最近 8 条进度（与
	// zb progress sync 共用渲染出口，必达不依赖模型主动查）。db 缺失/坏库/
	// 查询失败零追加，stdout 仍严格单行 JSON（fail-open）。
	if pt := inject.ProgressLedgerTail(*data, start); pt != "" {
		text += "\n" + pt
	}
	// 需求-用例追踪状态注入（2026-12-24）：待处理用户点/覆盖率/回归门状态。
	// 库缺失/坏库/查询失败零追加，stdout 仍严格单行 JSON（fail-open）。
	if tt := inject.TraceStatusTail(*data, start); tt != "" {
		text += "\n" + tt
	}
	// stdout 严格 {"additionalContext":"..."} 单行 JSON（hook 契约：多余键=校验失败）。
	out, err := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{text})
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

// readHookStdin 读取 hook stdin 全量（≤1MB）。stdin 是终端/非管道时不读
// （手工 zb inject 不阻塞）；读超时/出错返回 nil——所有异常统一回退 start
// 语义（fail-open，注入 hook 不得因 stdin 形态差异中断）。
func readHookStdin(f *os.File) []byte {
	if f == nil {
		return nil
	}
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	if fi.Mode()&os.ModeCharDevice != 0 {
		return nil // 终端：无 hook 输入
	}
	type readResult struct {
		b   []byte
		err error
	}
	ch := make(chan readResult, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(f, 1<<20))
		ch <- readResult{b: b, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil
		}
		return r.b
	case <-time.After(300 * time.Millisecond):
		return nil // 管道未关闭：不阻塞会话启动
	}
}

// cmdGuard 是 PreToolUse 围栏 hook 的进程壳。返回进程退出码：
// 0=放行（含一切 fail-open 路径：stdin 畸形/tool_name 不受管/command 与
// file_path 均空/--dir 缺/flag 解析失败/内部 panic/ask JSON 构造失败），
// 0=ask（stdout 单行严格 JSON，ZCode 弹用户批准），2=deny（stderr 已写
// 中文理由，ZCode 契约：exit 2 同会话重试单次调用，禁其他非零码——
// 语义未定义）。
func cmdGuard(args []string) int {
	return guardRun(args, os.Stdin, os.Stdout, os.Stderr, guard.AnalyzeSession)
}

// guardAnalyzeFunc 是围栏判定的注入点（测试注 panic 分析器验证 fail-open，
// 修复轮 ⑤）。rf=guard-rules.json 内容（B2 混合引擎），guardRun 每进程
// LoadRules 一次后传入（性能红线）。content/session=hook payload 与 stdin
// 侧透传（content=R-secret 匹配面；session=宿主子会话白名单撤销判定的键）。
type guardAnalyzeFunc func(toolName, command, filePath, content, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf guard.RulesFile) guard.Verdict

// maxGitUpwardLevels 限制 git 根上探层级：正常 repo 嵌套远小于此，纯防
// 病态深目录下的无谓 stat 循环。
const maxGitUpwardLevels = 32

// nearestTaskDir 从 dir 向上找最近含 task/ 子目录的祖先（含自身），层级
// 上限同 maxGitUpwardLevels；找不到返回 ""。inject 的 B4 进度段以此定位
// 项目 task/（工作流约定：计划文件落项目 task/，cwd 可能在其子目录）。
func nearestTaskDir(dir string) string {
	cur := dir
	for i := 0; i < maxGitUpwardLevels; i++ {
		if fi, err := os.Stat(filepath.Join(cur, "task")); err == nil && fi.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
	return ""
}

// gitRootUpward 从 dir 起向上找最近的含 .git 祖先（含 dir 自身），命中即
// 返回该祖先。--dir=${ZCODE_PROJECT_DIR} 可能是会话打开的子目录，而围栏的
// 「项目=repo」语义要求白名单基准覆盖整个工作区（历史实证：子目录基准
// 把 repo 内 task/ 判为项目外连弹 ask）——祖先必含原 dir，单根替
// 换即可，无需双根。.git 兼容文件形态（worktree/submodule 指针）；stat 错
// 误视同未命中继续上探，全程未命中回退原值（fail-open：不收窄也不放大
// 既有基准）。
func gitRootUpward(dir string) string {
	d := strings.TrimSpace(dir)
	if d == "" {
		return dir
	}
	cur := filepath.Clean(d)
	for i := 0; i < maxGitUpwardLevels; i++ {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break // 盘根/UNC 顶：无更上层
		}
		cur = parent
	}
	return dir
}

// guardToolInput guard stdin 的 tool_input（M1 ①容错解码）。此前全 string
// 字段结构体任一字段收到 number/bool/array/object 即整包 Unmarshal 失败 →
// return 0 静默放行（实锤：new_string 真密钥+content:123 同包跳过 R-secret；
// 项目外 file_path+content:123 连 R-write ask 都不发）。改为自定义解码逐键
// 提取：string→用；number/bool/array/object/null→该键按缺失（空串，null 与
// 改前 json null→string 零值语义一致）。tool_input 级非对象（number/string/
// array/畸形）仍由外层 return 0 fail-open，与改前一致。新增字段须同步
// UnmarshalJSON 的逐键提取（同文件相邻，勿只加字段）。
type guardToolInput struct {
	// Command Bash 命令面（R-del/R-write/R-secret 之外的各 Bash 判定面）。
	Command string `json:"command"`
	// 路径字段变体：file_path 是规范名，候选序与 app.asar 的
	// 客户端候选表一致（查证结论 2）。Filename 第三方 MCP 写通道键
	// （M1 ⑤，zb 自有工具不用，仅堵第三方面）；裸 file 键不收（评审
	// 2026-12-18 warning）——裸 file 多为读取语义（zb mcp__zb__log 即用
	// file 传项目外日志路径），收进来对只读工具弹 ask 误报，写面由
	// Filename 承担。
	FilePath     string `json:"file_path"`
	FilePathCC   string `json:"filePath"`
	Path         string `json:"path"`
	TargetPath   string `json:"target_path"`
	TargetCC     string `json:"targetPath"`
	NotebookPath string `json:"notebook_path"`
	Filename     string `json:"filename"`
	// Edits/NewSource 派生拼接字段（修 7 B3，无 json 键，UnmarshalJSON 填充）：
	// Edits=MultiEdit edits[] 逐项 new_string/newString/NewString/new_text/
	// newText/NewText 变体合并；NewSource=NotebookEdit 的 new_source/newSource
	// 单元格新内容（old_source 是被移除的旧内容，不拼——删密钥的合法编辑
	// 不得误报）。两者只进 R-secret 匹配面。
	Edits     string `json:"-"`
	NewSource string `json:"-"`
	File      string `json:"file"`
	// Content Write/Edit 的写入内容（R-secret 密钥内容防护匹配面；
	// Bash 面 command 有值 content 空，天然不参与）。
	Content string `json:"content"`
	// NewString Edit 的新内容：同样落盘，并入 R-secret 匹配面
	// （2026-12-17 tester 第九轮找到的既有缺口）。
	NewString string `json:"new_string"`
	// NewStringCC / NewStringPC / NewTextCC / NewTextPC 候选表里的
	// camel 与 Pascal 变体，同样并入——内容字段 snake/camel/Pascal
	// 全档口径（2026-12-17 评审缺陷 1：漏 newText/NewText 时换字段名
	// 的 Edit 密钥内容绕过 R-secret）。
	NewStringCC string `json:"newString"`
	NewStringPC string `json:"NewString"`
	NewText     string `json:"new_text"`
	NewTextCC   string `json:"newText"`
	NewTextPC   string `json:"NewText"`
	// Prompt/SubagentType Agent 派发的任务书与子代理类型（R-dispatch
	// 锚点合规判定面，2026-11-03）；subagent_type 为规范 snake_case
	// 名，camel 变体防御同 file_path 先例。其余工具无此字段恒空串。
	Prompt       string `json:"prompt"`
	SubagentType string `json:"subagent_type"`
	SubagentCC   string `json:"subagentType"`
}

// UnmarshalJSON 容错解码（M1 ①）：先按 map 解析，字符串字段逐键提取，
// 非字符串值按缺失处理。提取失败（非对象）原样上抛给外层 fail-open。
func (t *guardToolInput) UnmarshalJSON(b []byte) error {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*t = guardToolInput{
		Command:      toolStr(m, "command"),
		FilePath:     toolStr(m, "file_path"),
		FilePathCC:   toolStr(m, "filePath"),
		Path:         toolStr(m, "path"),
		TargetPath:   toolStr(m, "target_path"),
		TargetCC:     toolStr(m, "targetPath"),
		NotebookPath: toolStr(m, "notebook_path"),
		Filename:     toolStr(m, "filename"),
		Content:      toolStr(m, "content"),
		NewString:    toolStr(m, "new_string"),
		NewStringCC:  toolStr(m, "newString"),
		NewStringPC:  toolStr(m, "NewString"),
		NewText:      toolStr(m, "new_text"),
		NewTextCC:    toolStr(m, "newText"),
		NewTextPC:    toolStr(m, "NewText"),
		Prompt:       toolStr(m, "prompt"),
		SubagentType: toolStr(m, "subagent_type"),
		SubagentCC:   toolStr(m, "subagentType"),
		NewSource:    joinedVarStr(m, "new_source", "newSource"),
		Edits:        editsSecretText(m["edits"]),
	}
	return nil
}

// toolStr 单键字符串提取（M1 ①）：string→值；其余类型（含 null）→缺失空串。
// 修 8：精确 miss 后做一次大小写不敏感回退——encoding/json 结构体解码对键
// 大小写不敏感（FILE_PATH/Content 改前会被分析），自定义 map 解码丢了该
// 语义会让清单外大写键静默按缺失（deny→allow 方向收窄）；tool_input 键数
// 小，线性扫描可接受。
func toolStr(m map[string]any, key string) string {
	if s, ok := m[key].(string); ok {
		return s
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	return ""
}

// joinedVarStr 多候选键取首个非空字符串值（修 7 B3）。
func joinedVarStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// editsSecretText MultiEdit 的 edits[] 逐项内容变体拼接（修 7 B3，R-secret
// 匹配面）：每项取 new_string/newString/NewString/new_text/newText/NewText
// 非空字符串值合并；非对象项跳过。
func editsSecretText(v any) string {
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, it := range arr {
		obj, ok := it.(map[string]any)
		if !ok {
			continue
		}
		for _, k := range []string{"new_string", "newString", "NewString", "new_text", "newText", "NewText"} {
			if s, ok := obj[k].(string); ok && s != "" {
				b.WriteString(s)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

// guardRun 与进程壳分离的 IO 核（测试注入 stdin/stdout/stderr/analyzeFn）。
// deny=exit 2+stderr / ask=exit 0+stdout ask JSON / allow=exit 0 空 stdout，
// 两通道不可混用（领域致命项 2）；defer recover 一律归 0：围栏自身故障
// 不得挡死会话所有工具调用。
func guardRun(args []string, stdin io.Reader, stdout, stderr io.Writer, analyzeFn guardAnalyzeFunc) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open（致命项 1）：分析器 panic 也放行
		}
	}()
	fs := flag.NewFlagSet("guard", flag.ContinueOnError)
	// flag 错误信息丢弃：hook 的 stderr 只承载 deny 理由（ZCode 会把
	// stderr 回传模型），解析噪声不掺入（修复轮 ⑥）。
	fs.SetOutput(io.Discard)
	data := fs.String("data", "", "数据根（拼保护名单提示与留痕路径，不打开库）")
	dir := fs.String("dir", "", "项目根=${ZCODE_PROJECT_DIR}（白名单基准，缺省=放行）")
	// S1 根锚定键：${CLAUDE_SESSION_ID}（install 侧注入）；缺省/未展开
	// 字面量=不锚，走现行为（AnchorSessionRoot 内 fail-open）。
	session := fs.String("session", "", "会话 id（根锚定键，缺省=不锚定基线）")
	if err := fs.Parse(args); err != nil {
		return 0 // fail-open：hook 进程禁因 flag 误用挡死会话
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return 0
	}
	var payload struct {
		ToolName    string         `json:"tool_name"`
		ToolInput   guardToolInput `json:"tool_input"`
		Cwd         string         `json:"cwd"`
		SessionID   string         `json:"session_id"`
		SessionIDCC string         `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	// 载荷 cwd 带 \\?\（或 //?/）扩展长度前缀时先剥掉：它是同一目录的另一种
	// 写法，不剥会让「相对路径按 cwd 拼绝对」处处判成项目外（计划检查、
	// 写入归属、worktree 拦截都吃这个 cwd，所以在入口归一一次）。
	payload.Cwd = guard.StripPlanPathExtPrefix(payload.Cwd)
	// allowOut 三策第二条（2026-11-15 用户拍板扩大到全部工具）：放行出口
	// 统一输出 allow 决策=项目内/无判定面操作免审批（含 Read/Glob/mcp__*
	// 等全工具）。畸形输入路径（flag/stdin/JSON 解析失败）不输出——保守走
	// ZCode 原权限流程，fail-open 不越权。交互类工具（AskUserQuestion 等）
	// 例外：allow 决策会短路 ZCode 的问答/批准 UI（handler 收不到 answers
	// 直接报错），必须静默走原生 ask 流程——见 guard.IsInteractiveTool。
	allowOut := func() int {
		if guard.IsInteractiveTool(payload.ToolName) {
			return 0
		}
		// PreToolUse 放行时前置落盘双派 dispatch（仅 Agent/Task 且仅放行时），
		// 根治 blocking 模式下两个子代理串行返回导致 PostToolUse 误报。
		if payload.ToolName == "Agent" || payload.ToolName == "Task" {
			sub := firstNonEmpty(payload.ToolInput.SubagentType, payload.ToolInput.SubagentCC)
			sid := firstNonEmpty(payload.SessionID, payload.SessionIDCC)
			if sub != "" && sid != "" {
				if home, herr := os.UserHomeDir(); herr == nil && strings.TrimSpace(home) != "" {
					// 开关门控：配置缺失/损坏=三源全关（零写入）。
					pairs := dualdispatch.LoadPairConfig(*data)
					dualdispatch.Record(sid, sub, dualdispatch.Options{
						StatePath: dualdispatch.StatePath(*data),
						AgentsDir: filepath.Join(home, ".zcode", "agents"),
						Pairs:     &pairs,
					})
				}
			}
		}
		if js, ok := guard.AllowVerdict("zb guard：项目内/白名单操作（围栏规则未命中）"); ok {
			fmt.Fprintln(stdout, js)
		}
		return 0
	}
	filePath := firstNonEmpty(payload.ToolInput.FilePath, payload.ToolInput.FilePathCC,
		payload.ToolInput.Path, payload.ToolInput.TargetPath, payload.ToolInput.TargetCC,
		payload.ToolInput.NotebookPath, payload.ToolInput.Filename) // M1 ⑤+修 7：第三方 MCP filename 写通道键与 NotebookEdit notebook_path
	// MCP 工具通道（2026-11-23）：tool_input 结构随服务而异，额外按
	// map[string]any 解析一份供 guard.AnalyzeMCP（run_exec argv/run_script
	// 载荷/net_fetch save_to/通用 output 类键）。
	isMCP := strings.HasPrefix(payload.ToolName, "mcp__")
	var rawToolInput map[string]any
	if isMCP {
		var rawIn struct {
			ToolInput map[string]any `json:"tool_input"`
		}
		if err := json.Unmarshal(raw, &rawIn); err == nil {
			rawToolInput = rawIn.ToolInput
		}
	}
	// worktree 拦截器（2026-12-12 试行，guard_worktree.go）：coder 派发无
	// 「工作根=」→ 建独立 worktree 后 deny；子代理 Edit/Write 越界 → deny。
	// 挂接点选在工具名白名单分流前：Task 不经下方 Agent 分流
	//（default→allowOut），此处才能覆盖；Bash/Read 等非目标工具只付一次
	// 工具名比较（零 IO）。projRoot/dataRoot 取 flag 现值（任务书口径）：
	// --dir 空回退 payload.Cwd；--data 是 db 目录、留痕放其父；hitsPath 空
	// 时 RecordHit 自身 no-op。
	wtSession := firstNonEmpty(payload.SessionID, payload.SessionIDCC)
	wtRes := worktreeGuardShell(worktreeGuardInput{
		ToolName:     payload.ToolName,
		Prompt:       payload.ToolInput.Prompt,
		SubagentType: firstNonEmpty(payload.ToolInput.SubagentType, payload.ToolInput.SubagentCC),
		FilePath:     filePath,
		Command:      payload.ToolInput.Command,
		Cwd:          payload.Cwd,
		SessionID:    wtSession,
		ProjDir:      strings.TrimSpace(*dir),
	})
	if wtRes.Deny || wtRes.AllowHit {
		wtDirRaw := strings.TrimSpace(*dir)
		wtHitsPath := ""
		if strings.TrimSpace(*data) != "" {
			wtHitsPath = filepath.Join(filepath.Dir(*data), guard.HitsFile)
		}
		wtProjRoot := wtDirRaw
		if wtProjRoot == "" {
			wtProjRoot = payload.Cwd
		}
		wtCmd := payload.ToolInput.Command
		if wtCmd == "" {
			wtCmd = filePath
		}
		action := "deny-wt"
		if !wtRes.Deny {
			action = "allow-wt" // fail-open/熔断留痕（R-wt 观测闭环）
		}
		guard.RecordHit(wtHitsPath, "R-wt", action, wtRes.HitPaths, wtProjRoot,
			wtCmd, payload.Cwd, *session, wtDirRaw)
	}
	if wtRes.Deny {
		fmt.Fprintln(stderr, wtRes.Reason)
		return 2
	}
	// matcher=.*（2026-11-15 三策第二条扩大到全部工具）；Agent 在下方三
	// 拦截器分流块短路，不受管名防御性放行+allow。OffPeakCreate 无专门
	// 分支：2026-11-23 撤 R-offpeak-model 模型名硬拦（模型一律继承默认），
	// 与其余免判定工具同走 default→allowOut。MCP 工具不再 default 放行：
	// 执行面（run_exec/run_script/net_fetch）与写型键扫描进 AnalyzeMCP。
	switch payload.ToolName {
	case "Bash", "Write", "Edit", "ApplyPatch", "MultiEdit", "NotebookEdit", "Agent": // 修 7 B3：MultiEdit/NotebookEdit 补分流（default 放行曾双绕）
	default:
		if !isMCP {
			return allowOut()
		}
	}
	// Agent 的判定面是 prompt（无 command/file_path）：早退条件对其放开，
	// 否则派发 payload 在此被提前放行、三拦截器分流不可达（首测实证）。
	// --dir 空为半配置态（install 恒传）：保守静默走原权限流程；无判定面
	// 的常规调用（TaskOutput/Glob 等）放行+allow。MCP 无 command/file_path
	// 但判定面在 rawToolInput，故不早退。
	if *dir == "" {
		return 0
	}
	if payload.ToolInput.Command == "" && filePath == "" && payload.ToolName != "Agent" && !isMCP {
		return allowOut()
	}
	// B2：规则文件 <数据根>/guard-rules.json（与留痕同级）。load 失败一律
	// 零值=只用内置规则（fail-open；坏正则条目的 stderr 单次提示由
	// LoadRules 内部发出）；--data 缺省不 load（与留痕同策）。
	var rf guard.RulesFile
	// dataRoot=<数据根>（--data 是 db 目录，规则/留痕/锚定状态放其父，
	// B1/B2 契约同源）；--data 缺省=空串，各使用方判空降级（fail-open）。
	dataRoot := ""
	if *data != "" {
		dataRoot = filepath.Dir(*data)
		rf, _ = guard.LoadRules(dataRoot)
	}
	// 宿主子会话白名单撤销判定注入（2026-11-16）：guard 包默认 nil=全部按
	// 非宿主（agent 沙箱等无数据根调用方零改动），guardRun 进程内绑定数据根
	// 定位 host-subsessions.jsonl。dataRoot 空（--data 缺省）时 IsHostSubsession
	// fail-open 恒 false=不撤销（与规则/留痕同策）。
	guard.HostSubChecker = func(sid string) bool { return guard.IsHostSubsession(dataRoot, sid) }
	// projRoot 语义变更（2026-09-19 缺口 A 修复）：--dir=hook 注册的
	// ${ZCODE_PROJECT_DIR}（会话打开的项目根）优先直接作白名单基准——
	// 原 gitRootUpward 上探曾在嵌套子仓库场景把基准收窄（历史实证留痕
	// project=<repo>/tmp/nested：主仓库文件判外连弹 ask）；
	// 「项目=会话打开根」语义下 cwd 在子仓库不收窄基准。--dir 全空白
	// （hook 契约下不可达的防御路径：上方已拦空串）才从 stdin cwd 上探
	// git 根兜底。留痕 project 同步记该基准，保证证据与判定口径一致。
	// S1 会话根锚定（2026-09-21）：${ZCODE_PROJECT_DIR} 展开值跟随 Bash
	// cd 漂移（历史实证），按 session 首见固化基线、漂移不改
	// 基线；无 --session/字面量未展开/状态文件坏全退现行为（fail-open）。
	// 无数据根=不锚（与留痕/规则文件同策）。锚定只影响 projRoot 一个值。
	dirRaw := strings.TrimSpace(*dir) // 留痕 dir_raw=即时 --dir（TrimSpace 后，drift 证据：≠project 即漂移）
	projRoot := dirRaw
	if projRoot == "" {
		projRoot = gitRootUpward(payload.Cwd)
	} else if dataRoot != "" {
		projRoot = guard.AnchorSessionRoot(filepath.Join(dataRoot, guard.RootsFile),
			*session, projRoot, time.Now())
	}
	// 留痕路径=<数据根>/guard-hits.jsonl：--data 是 db 目录，留痕放其父
	//（B1 契约）；--data 缺省不记（fail-open 不阻断判定）。原位于 analyzeFn
	// 之后，2026-11-03 上移——三拦截器分流在 analyzeFn 前短路，留痕口径
	//（路径/cmd 基准）须先行可用。
	hitsPath := ""
	if dataRoot != "" {
		hitsPath = filepath.Join(dataRoot, guard.HitsFile)
	}
	hitCmd := payload.ToolInput.Command
	if hitCmd == "" {
		hitCmd = filePath // Write/Edit 无命令面：留痕 cmd 记目标路径
	}
	if hitCmd == "" && isMCP {
		hitCmd = mcpHitCmd(payload.ToolName, rawToolInput)
	}
	// ---- 三拦截器分流（2026-11-03 全流程节点强化批次 1-3）：guardRun 直调
	// 仿 OffPeakCreate 先例，不进 AnalyzeSession 工具名 switch（签名零扰动）。
	// IO（os.Stat/exec git/读计划与模板）全在壳侧 helper（guard_workflow.go），
	// guard 包新函数只收文本（零 IO 毫秒级不变量）。deny=stderr 理由+留痕+
	// exit 2 与规则面同协议；rule id 用新前缀（R-dispatch/R-plan/R-diff）防
	// 与既有 hits 统计混淆。----
	switch payload.ToolName {
	case "Agent":
		// dispatch-check：派发 prompt 锚点合规（存在性/先 Read 条款）；
		// 合规派发与无引用派发都放行。Agent 无规则面，显式短路（default
		// 分支恒 allow 同语义）。
		// builtin_overrides 门控（2026-11-03 P2，B2「内置规则全部可关」）：
		// 四条流程拦截器判定走壳侧不经 evalRules，此处逐条查同一 overrides
		// 面；rf 零值（--data 缺省/load 失败）BuiltinDisabled 恒 false=
		// 不门控拦截器照跑，fail-open 保持现行为。
		sub := firstNonEmpty(payload.ToolInput.SubagentType, payload.ToolInput.SubagentCC)
		if !rf.BuiltinDisabled("R-dispatch") {
			if reason, denied := dispatchCheckShell(payload.ToolInput.Prompt, sub, payload.Cwd, projRoot); denied {
				fmt.Fprintln(stderr, reason)
				guard.RecordHit(hitsPath, "R-dispatch", "deny", nil, projRoot,
					payload.ToolInput.Prompt, payload.Cwd, *session, dirRaw)
				return 2
			}
		}
		// reviewer-mag（批次 5）：dispatch 违例优先（上方已 return 2），本弹夹
		// 是增强非门槛——仅 reviewer 派发查 lessons 关联面；--data 空与不留痕
		// 同策跳过。deny 走既有 stderr+留痕+exit 2 通道。
		if strings.EqualFold(strings.TrimSpace(sub), "reviewer") && *data != "" && !rf.BuiltinDisabled("R-reviewer-mag") {
			if reason, denied := reviewerMagShell(*data, projRoot, payload.ToolInput.Prompt); denied {
				fmt.Fprintln(stderr, reason)
				guard.RecordHit(hitsPath, "R-reviewer-mag", "deny", nil, projRoot,
					payload.ToolInput.Prompt, payload.Cwd, *session, dirRaw)
				return 2
			}
		}
		return allowOut()
	case "Write":
		// plan-check：仅拦新建（盘上不存在）task/*.md；Edit 与已存在文件
		// 天然不进（壳侧 stat 判定），deny 后不走下方规则面（缺项必拦，
		// fail-closed）。builtin_overrides 门控同 R-dispatch。
		if !rf.BuiltinDisabled("R-plan") {
			if reason, denied := planCheckShell(filePath, payload.ToolInput.Content, projRoot, payload.Cwd); denied {
				fmt.Fprintln(stderr, reason)
				guard.RecordHit(hitsPath, "R-plan", "deny", []string{filePath}, projRoot,
					hitCmd, payload.Cwd, *session, dirRaw)
				return 2
			}
		}
	case "Bash":
		// diff-check：git commit 的 staged 面须在计划清单内；一切不可核验
		// 形态（git 缺失/超时/无计划/无清单）壳侧已放行（fail-open）。
		// builtin_overrides 门控同 R-dispatch。
		if !rf.BuiltinDisabled("R-diff") {
			if reason, denied := diffCheckShell(payload.ToolInput.Command, projRoot); denied {
				fmt.Fprintln(stderr, reason)
				guard.RecordHit(hitsPath, "R-diff", "deny", nil, projRoot,
					hitCmd, payload.Cwd, *session, dirRaw)
				return 2
			}
		}
		// 需求-用例回归门（2026-12-24）：git commit 前要求最近一次 zb trace run
		// 全量通过且工作树/用例未变化；无台账库/无 auto 用例/git 异常 fail-open。
		if !rf.BuiltinDisabled("R-trace") && strings.TrimSpace(*data) != "" &&
			ledger.IsGitCommitCommand(payload.ToolInput.Command) {
			if reason, denied := traceCommitGateShell(*data, projRoot, payload.ToolInput.Command); denied {
				fmt.Fprintln(stderr, reason)
				guard.RecordHit(hitsPath, "R-trace", "deny", nil, projRoot,
					hitCmd, payload.Cwd, *session, dirRaw)
				return 2
			}
		}
	}
	// 闲时票只读查询（2026-11-24 围栏写入三档）：session_id 已在上方解析，
	// 查 tasks-index running 票注入 guard——「项目外∧白名单外写」闲时折 deny
	//（闲时无批准面，直接拒绝安全收敛）。查询失败/库缺失一律按
	// false（fail-open 走正常 ask；禁 fail-closed 全局 deny）。
	offPeak := false
	if payload.SessionID != "" {
		if home, homeErr := os.UserHomeDir(); homeErr == nil {
			offPeak, _ = stale.OffPeakSessionRunning(home, payload.SessionID)
		}
	}
	// junction/symlink 写穿预解析（2026-11-26 批次 D）：分析器保持纯函数零 IO
	// 不变量，解析放壳层（仿 R-diff 壳侧预演先例）——realpath(项目根) 与
	// realpath(cwd) 各一次 + 「文本上落在项目根前缀内」的绝对路径候选按最近
	// 存在祖先解析真实目标；结果经 rf 非序列化字段带回判定（JunctionMap
	// 前缀替换重判 + ExtraRoots 根别名）。解析失败（IO 错误/悬垂 junction/
	// 预算耗尽）fail-open 按字面路径原判定（禁升格 deny）；全程有界
	// （≤8 次 stat 级调用 + ≤4 候选，guard 每工具调用热路径红线）。
	{
		budget := guard.MaxJunctionResolveStats
		texts := []string{payload.ToolInput.Command, filePath}
		if isMCP {
			if b, err := json.Marshal(rawToolInput); err == nil {
				texts = append(texts, string(b)) // MCP 面（run_exec argv/run_script 载荷/net_fetch save_to）
			}
		}
		rf.JunctionMap, rf.ExtraRoots = guard.ResolveWriteThroughJunctions(
			texts, payload.Cwd, projRoot, func(abs string) (string, string, bool) {
				return guard.ResolveNearestExistingAncestor(abs, &budget)
			})
	}
	var v guard.Verdict
	secretText := payload.ToolInput.Content
	for _, extra := range []string{payload.ToolInput.NewString, payload.ToolInput.NewStringCC,
		payload.ToolInput.NewStringPC, payload.ToolInput.NewText, payload.ToolInput.NewTextCC,
		payload.ToolInput.NewTextPC, payload.ToolInput.Edits, payload.ToolInput.NewSource} {
		if extra != "" {
			secretText += "\n" + extra
		}
	}
	if isMCP {
		v = guard.AnalyzeMCP(payload.ToolName, rawToolInput, payload.Cwd, projRoot, *session,
			guard.EnvTempDirs(), guard.ProtectDirs(*data), rf, offPeak)
	} else if offPeak {
		v = guard.AnalyzeSessionOffPeak(payload.ToolName, payload.ToolInput.Command, filePath, secretText,
			payload.Cwd, projRoot, *session, guard.EnvTempDirs(), guard.ProtectDirs(*data), rf)
	} else {
		v = analyzeFn(payload.ToolName, payload.ToolInput.Command, filePath, secretText,
			payload.Cwd, projRoot, *session, guard.EnvTempDirs(), guard.ProtectDirs(*data), rf)
	}
	switch v.Decision {
	case guard.DecisionDeny:
		reason := v.Reason
		if v.Rule == "R-write" {
			// 宿主子会话白名单撤销后落入保护名单（~/.zcode 等从严项）也走
			// 本分支（2026-11-16 e2e 实证）：换宿主专用文案+deny-hostsub
			// 标签与 ask 出口同口径；「等待批准」通用文案对无人值守子会话
			// 是假希望。
			if !guard.IsSubagent(payload.SessionID) &&
				guard.IsHostSubsession(dataRoot, payload.SessionID) {
				fmt.Fprintln(stderr, "【zb 围栏】宿主子会话（CreateSession 编排会话）项目外写被拒（白名单/保护名单不豁免）："+
					strings.Join(v.Paths, "；")+"。产出请落当前项目目录；确需写全局/外部路径由主会话执行或用户 zb rule allow add 授权。")
				guard.RecordHit(hitsPath, v.Rule, "deny-hostsub", v.Paths, projRoot, hitCmd, payload.Cwd, *session, dirRaw)
				return 2
			}
			// 会话临时白名单已移除（2026-11-26）：文案尾不再追加 --session
			// 加白指引，改指路固定白名单——只能由用户本人添加。仅 --session
			// 非空（调用方在尝试已移除的机制）时追加；不带 --session 的普通
			// 拦截文案与改动前逐字一致（「其他逻辑不要动」）。
			if strings.TrimSpace(*session) != "" {
				reason = guard.AppendUserAllowHint(reason)
			}
		}
		fmt.Fprintln(stderr, reason)
		guard.RecordHit(hitsPath, v.Rule, "deny", v.Paths, projRoot, hitCmd, payload.Cwd, *session, dirRaw)
		return 2
	case guard.DecisionAsk:
		// 通道差异化（2026-11-15 用户三策拍板）：宿主子会话
		// 无批准面（无人值守不等待批准弹窗）→ ask 折 deny 直接拒绝；手动主会话
		// → ask 弹窗（引擎补丁默认 1 分钟超时自动拒绝并继续）。子会话
		// 判定=stdin session_id 查 ZCode db parent_id（IsSubagent，fail-open
		// 按主会话）。
		nativeSub := guard.IsSubagent(payload.SessionID)
		// 宿主子会话（2026-11-16）：CreateSession 编排会话 parent_id 为空，
		// IsSubagent 判不了，按 posttool 留痕判定；仅失去白名单豁免（白名单
		// 路径在 guard 链已翻转回 ask 进本分支），项目内路径根本不进 ask。
		hostSub := !nativeSub && guard.IsHostSubsession(dataRoot, payload.SessionID)
		if nativeSub || hostSub {
			if hostSub {
				fmt.Fprintln(stderr, "【zb 围栏】宿主子会话（CreateSession 编排会话）项目外写被拒（白名单不豁免）："+
					strings.Join(v.Paths, "；")+"。产出请落当前项目目录；确需写全局/外部路径由主会话执行或用户 zb rule allow add 授权。")
				guard.RecordHit(hitsPath, v.Rule, "deny-hostsub", v.Paths, projRoot, hitCmd, payload.Cwd, *session, dirRaw)
				return 2
			}
			fmt.Fprintln(stderr, "围栏拦截（子代理会话无批准面，项目外操作直接拒绝；规则 "+v.Rule+"）：项目外写/删不被允许。目标若确属白名单应走的目录，联系主代理在 allow_paths 加白；否则改项目内路径。")
			guard.RecordHit(hitsPath, v.Rule, "deny-subagent", v.Paths, projRoot, hitCmd, payload.Cwd, *session, dirRaw)
			return 2
		}
		// R-write 的 ask reason 尾也挂加白指路（弹窗用户可见；固定白名单只能
		// 由用户本人添加——会话临时白名单 2026-11-26 已移除；其余规则原文）。
		// 仅 --session 非空时追加（与 deny 出口同口径）：不带 --session 的普通
		// 拦截文案与改动前逐字一致（「其他逻辑不要动」）。
		reason := v.Reason
		if v.Rule == "R-write" && strings.TrimSpace(*session) != "" {
			reason = guard.AppendUserAllowHint(reason)
		}
		js, ok := guard.AskVerdict(reason)
		if !ok {
			return 0 // JSON 构造失败 fail-open 转 allow（致命项 1）
		}
		fmt.Fprintln(stdout, js)
		guard.RecordHit(hitsPath, v.Rule, "ask", v.Paths, projRoot, hitCmd, payload.Cwd, *session, dirRaw)
		return 0
	default:
		// allow_paths 白名单放行（R-write/R-del 全量豁免短路，Verdict 带
		// Rule；常规放行 Rule 恒空零开销）：留痕 action=allow 供 /review
		// 围栏区回看挂机期间的自动放行（审计契约）。
		if v.Rule != "" {
			guard.RecordHit(hitsPath, v.Rule, "allow", v.Paths, projRoot, hitCmd, payload.Cwd, *session, dirRaw)
		}
		// 项目内/白名单免审批（2026-11-15 三策第二条扩大到全部工具）：能
		// 走到放行出口（危险命令 deny、项目外 ask 已分流）= 项目内或无
		// 判定面操作 → allow 决策跳过 ZCode 审批弹窗。allow 出口是常态
		// 路径，不留痕（hits 文件会被每次工具调用刷爆；拦截面留痕已足够
		// 审计）。
		return allowOut()
	}
}

// ---- zb audit-sessions：宿主会话规范命名核查（2026-11-16，宿主子会话
// 围栏待遇配套）----
//
// 数据源=<数据根>/host-subsessions.jsonl（posttool 对 CreateSession/
// RenameSession 的留痕）。口径：按 session 聚合（create ts、最后 rename 的
// extra 当 title、事件数），--days 过滤 create 时间（无 create 行的会话无法
// 断代，保留并必属未命名）；「已命名」=最后 title 含「子代理」（宿主通道
// 派发规范：建会话须 RenameSession 设标题「子代理<角色>：<任务>」）。
// 恒 exit 0（核查报告，非门禁）。

func cmdAuditSessions(args []string) error {
	fs := flag.NewFlagSet("audit-sessions", flag.ExitOnError)
	days := fs.Int("days", 7, "回看天数（按 create 时间过滤）")
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dataRoot := ""
	if *data != "" {
		dataRoot = filepath.Dir(*data)
	}
	events, err := guard.LoadHostEvents(dataRoot)
	if err != nil {
		// IO 错降级为报告内 WARN 行+空清单核查，恒 exit 0（2026-11-16 审计
		// P2-3：核查报告非门禁，与 usage 报告命令同口径——上抛致 exit 1 会被
		// 脚本误判为命令失败）。
		fmt.Printf("WARN: 宿主会话事件读取失败，按空清单核查（%v）\n\n", err)
		events = nil
	}
	fmt.Print(auditSessionsReport(events, *days, time.Now()))
	return nil
}

// auditSessionsReport 聚合事件渲染核查报告（纯函数供单测）：违规清单行=
// 短 id（前 8 字符）/创建时间/title 或 <未命名>；汇总行「N 会话，M 未按
// 规范命名」；零会话打印「无记录」。
func auditSessionsReport(events []guard.HostEvent, days int, now time.Time) string {
	cutoff := now.AddDate(0, 0, -days)
	type sessAgg struct {
		create    time.Time
		hasCreate bool
		title     string
	}
	bySess := map[string]*sessAgg{}
	var order []string // 文件序=时间序，保序输出
	for _, e := range events {
		a, ok := bySess[e.SessionID]
		if !ok {
			a = &sessAgg{}
			bySess[e.SessionID] = a
			order = append(order, e.SessionID)
		}
		switch e.Event {
		case "create":
			if !a.hasCreate || e.Ts.Before(a.create) {
				a.create, a.hasCreate = e.Ts, true
			}
		case "rename":
			a.title = e.Extra // 最后 rename 胜
		}
	}
	var bad []string
	total := 0
	for _, sid := range order {
		a := bySess[sid]
		if a.hasCreate && a.create.Before(cutoff) {
			continue // --days 窗外
		}
		total++
		if strings.Contains(a.title, "子代理") {
			continue
		}
		short := sid
		if sr := []rune(short); len(sr) > 8 {
			short = string(sr[:8])
		}
		ts := "<无 create>"
		if a.hasCreate {
			ts = a.create.Format("2006-01-02 15:04")
		}
		title := a.title
		if title == "" {
			title = "<未命名>"
		}
		bad = append(bad, fmt.Sprintf("  %s  %s  %s", short, ts, title))
	}
	if total == 0 {
		return "无记录\n"
	}
	var sb strings.Builder
	if len(bad) > 0 {
		sb.WriteString("未按规范命名（标题须含「子代理」）：\n")
		for _, l := range bad {
			sb.WriteString(l + "\n")
		}
	}
	fmt.Fprintf(&sb, "%d 会话，%d 未按规范命名\n", total, len(bad))
	return sb.String()
}

// ---- zb rule：围栏规则管理（B2 规则文件化；写路径=LoadRules→改→SaveRules，
// 与 serve API 共用 SaveRules 单入口；文件在 <数据根>/guard-rules.json） ----

func cmdRule(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: zb rule list|add|enable|disable|remove|allow（zb help 详见）")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return cmdRuleList(rest)
	case "add":
		return cmdRuleAdd(rest)
	case "enable", "disable":
		return cmdRuleToggle(sub, rest)
	case "remove":
		return cmdRuleRemove(rest)
	case "allow":
		return cmdRuleAllow(rest)
	default:
		return fmt.Errorf("未知 rule 子命令: %s", sub)
	}
}

// ---- zb rule allow：allow_paths 白名单管理（写路径仍 LoadRules→改→
// SaveRules 单入口；条目身份=（目录性，normalize 后形态）——D:\x（文件）
// 与 D:\x\（目录）是两条不同条目。白名单条目的增删每次须经用户明示同意
// （计划流程约束，落 AGENTS.md）。 ----

func cmdRuleAllow(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: zb rule allow add|remove|list <path> [--data D]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		return cmdRuleAllowAdd(rest)
	case "remove":
		return cmdRuleAllowRemove(rest)
	case "list":
		return cmdRuleAllowList(rest)
	default:
		return fmt.Errorf("未知 rule allow 子命令: %s", sub)
	}
}

// errSessionAllowRemoved 会话临时白名单（2026-11-26 退役）的 --session 形态
// 统一报错：固定白名单只能由用户本人增删（zb 设置页，或本 CLI 不带
// --session）——会话/agent 不得自行加白。
func errSessionAllowRemoved(sub string) error {
	if sub == "remove" {
		return fmt.Errorf("会话临时白名单已移除；固定白名单条目请由用户本人在 zb 设置页删除，" +
			"或由用户执行 zb rule allow remove <path>（不带 --session）")
	}
	return fmt.Errorf("会话临时白名单已移除（会话不得自行加白）；固定白名单请由用户本人在 zb 设置页添加，" +
		"或由用户执行 zb rule allow add <path>（不带 --session）")
}

func cmdRuleAllowAdd(args []string) error {
	data, _, session, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	// 会话临时白名单已移除（2026-11-26）：--session 形态一律拒绝并指路，
	// 识别先于任何读写（规则文件零触碰）。
	if session = strings.TrimSpace(session); session != "" {
		return errSessionAllowRemoved("add")
	}
	if len(pos) != 1 {
		return fmt.Errorf("用法: zb rule allow add <path> [--data D]")
	}
	entry := strings.TrimSpace(pos[0])
	if entry == "" {
		return fmt.Errorf("白名单条目不能为空")
	}
	// 重定向前缀按语义目标登记（2>/dev/null 与 /dev/null 同权，2026-10-30
	// 用户反馈「加不上」）：判定面目标是提取后的裸路径，条目带前缀则永不
	// 匹配——录入侧就地剥除，读侧 allowEntriesOf 同口径兜历史数据。无文件
	// 目标的形态（fd 复制/输入重定向/管道）显式拒收，不静默收下。
	switch core, form := guard.ParseAllowEntry(entry); form {
	case guard.FormWriteRedir:
		fmt.Printf("条目含重定向前缀，按其语义目标登记: %s → %s\n", entry, core)
		entry = core
	case guard.FormPlain:
		// 纯路径，原样
	case guard.FormFdDup:
		return fmt.Errorf("条目不是文件路径形态: %s（fd 复制/关闭如 2>&1、>&- 没有文件目标；"+
			"空设备族已内置放行；命令行里写含 `>` 的条目必须加引号，否则被 shell 当作重定向吞掉）", entry)
	case guard.FormInputRedir:
		return fmt.Errorf("条目是输入重定向（<、<<、<<<）: %s——白名单只豁免写/删目标，读源无需放行", entry)
	default: // FormNotPath
		return fmt.Errorf("条目不是文件路径形态: %s（管道或流标记无文件目标；含 `>`/`|` 的条目须加引号）", entry)
	}
	if guard.IsNullDeviceEntry(entry) {
		fmt.Println("提示：空设备族（/dev/null、nul、/dev/stderr、/dev/tty、/dev/fd/N）在围栏内已内置放行，此条目仅作显式留痕。")
	}
	root := ruleDataRoot(data)
	rf, _, err := ruleLoadOrErr(root) // 不存在=零值起骨架（SaveRules 补版本）
	if err != nil {
		return err
	}
	if !guard.RulesFileExists(root) {
		rf.Hints = guard.SeedHints() // CLI 首建骨架与 install/serve 同口径
	}
	if _, found := findAllowEntry(rf.AllowPaths, entry); found {
		return fmt.Errorf("白名单条目已存在（normalize 判重）: %s", entry)
	}
	rf.AllowPaths = append(rf.AllowPaths, entry)
	if err := guard.SaveRules(root, rf); err != nil {
		return err
	}
	fmt.Printf("已新增白名单条目 %s（%s，豁免 R-write/R-del 拦截）→ %s\n", entry,
		allowKindLabel(entry), filepath.Join(root, guard.RulesFileName))
	return nil
}

func cmdRuleAllowRemove(args []string) error {
	data, _, session, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	if strings.TrimSpace(session) != "" {
		return errSessionAllowRemoved("remove")
	}
	if len(pos) != 1 {
		return fmt.Errorf("用法: zb rule allow remove <path> [--data D]")
	}
	root := ruleDataRoot(data)
	rf, exists, err := ruleLoadOrErr(root)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("规则文件未创建（%s），无白名单条目", filepath.Join(root, guard.RulesFileName))
	}
	idx, found := findAllowEntry(rf.AllowPaths, pos[0])
	if !found {
		return fmt.Errorf("白名单条目不存在: %s（zb rule allow list 查看；目录条目以 \\ 或 / 结尾）", pos[0])
	}
	rf.AllowPaths = append(rf.AllowPaths[:idx], rf.AllowPaths[idx+1:]...)
	if err := guard.SaveRules(root, rf); err != nil {
		return err
	}
	fmt.Printf("已删除白名单条目: %s\n", pos[0])
	return nil
}

func cmdRuleAllowList(args []string) error {
	data, _, _, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("list 不接受位置参数: %v", pos)
	}
	root := ruleDataRoot(data)
	rf, _, err := ruleLoadOrErr(root)
	if err != nil {
		return err
	}
	fmt.Println("allow_paths 白名单（豁免 R-write/R-del 的拦截；其它 deny 组与用户规则不受影响；" +
		"条目可写 2>/path 形态，按语义目标登记）:")
	if len(rf.AllowPaths) == 0 {
		fmt.Println("  （空；zb rule allow add <path> 新增）")
		return nil
	}
	for _, e := range rf.AllowPaths {
		fmt.Printf("  %s（%s）\n", e, allowKindLabel(e))
	}
	return nil
}

// findAllowEntry 按（目录性，normalize 形态）身份查找条目，返回下标。
// normalize 传空 projectRoot：条目预期绝对/~/ 形态，相对形态退化字面判重
// （管理面兜底口径，与判定侧 projectRoot 基准不冲突——同一条目两种管理
// 形态仍判重）。
// findAllowEntry 按（目录性，归一化形态）身份查找条目。两侧都先剥重定向
// 前缀（StripRedirPrefix）：`2>/dev/null` 与 `/dev/null` 是同一身份，避免
// 历史条目与新写法判重漏配、删不掉。
func findAllowEntry(entries []string, entry string) (int, bool) {
	entry = strings.TrimSpace(entry)
	if core, changed := guard.StripRedirPrefix(entry); changed {
		entry = core
	}
	dir := guard.AllowDirEntry(entry)
	norm := guard.NormalizeAllowEntry(entry, "")
	for i, e := range entries {
		if core, changed := guard.StripRedirPrefix(strings.TrimSpace(e)); changed {
			e = core
		}
		if guard.AllowDirEntry(e) == dir && guard.NormalizeAllowEntry(e, "") == norm {
			return i, true
		}
	}
	return -1, false
}

func allowKindLabel(entry string) string {
	if guard.AllowDirEntry(entry) {
		return "目录前缀"
	}
	return "文件精确"
}

// splitRuleArgs 从参数列提取 --data D/--data=D、--lesson N/--lesson=N 与
// --session S/--session=S（其余位置参数原序返回；位置参数含 flag 字面量时
// 由 ValidateUserRule 拒）。--session 的唯一消费者是 rule allow add/remove
// 的「会话临时白名单已移除」报错（2026-11-26 退役）：保留解析是为了给出
// 明确指路，而不是把它当成位置参数误报用法错误。
func splitRuleArgs(args []string) (data string, lesson int, session string, pos []string, err error) {
	lesson = -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		takeValue := func(name string) (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s 缺值", name)
			}
			i++
			return args[i], nil
		}
		switch {
		case a == "--data" || a == "-data":
			if data, err = takeValue("--data"); err != nil {
				return
			}
		case strings.HasPrefix(a, "--data="):
			data = strings.TrimPrefix(a, "--data=")
		case a == "--lesson" || a == "-lesson":
			var v string
			if v, err = takeValue("--lesson"); err != nil {
				return
			}
			if lesson, err = strconv.Atoi(v); err != nil {
				return
			}
		case strings.HasPrefix(a, "--lesson="):
			if lesson, err = strconv.Atoi(strings.TrimPrefix(a, "--lesson=")); err != nil {
				return
			}
		case a == "--session" || a == "-session":
			if session, err = takeValue("--session"); err != nil {
				return
			}
		case strings.HasPrefix(a, "--session="):
			session = strings.TrimPrefix(a, "--session=")
		default:
			pos = append(pos, a)
		}
	}
	return
}

// ruleDataRoot 解析规则文件所在数据根（--data 是 db 目录，规则文件在其父；
// 缺省走 paths.DBDir 同源推导）。
func ruleDataRoot(data string) string {
	if data == "" {
		data = defaultDataDir()
	}
	return filepath.Dir(data)
}

// ruleLoadOrErr 加载规则文件：文件不存在返回零值+created=false（list 零写
// 副作用/add 起骨架）；存在但坏 JSON/版本不识别返回 err（写路径拒绝覆盖
// 手改坏文件，fail-closed）。
func ruleLoadOrErr(root string) (guard.RulesFile, bool, error) {
	if !guard.RulesFileExists(root) {
		return guard.RulesFile{}, false, nil
	}
	rf, err := guard.LoadRules(root)
	if err != nil {
		return guard.RulesFile{}, false, err
	}
	return rf, true, nil
}

// hitCountStr 渲染规则命中数（读失败= "-"）。
func hitCountStr(counts map[string]int, ok bool, id string) string {
	if !ok {
		return "-"
	}
	return strconv.Itoa(counts[id])
}

func cmdRuleList(args []string) error {
	data, _, _, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return fmt.Errorf("list 不接受位置参数: %v", pos)
	}
	root := ruleDataRoot(data)
	rf, exists, err := ruleLoadOrErr(root)
	if err != nil {
		return err
	}
	counts, ok := guard.AggregateHits(root)
	fmt.Println("内置规则（关闭: zb rule disable <id>；全部可关）:")
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "  ID\t动作\t状态\t命中\t说明")
	for _, b := range guard.BuiltinRules() {
		state := "启用"
		if rf.BuiltinDisabled(b.ID) {
			state = "已停用"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", b.ID, b.Kind, state,
			hitCountStr(counts, ok, b.ID), b.Desc)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "用户规则（zb rule add 新增；文件: "+filepath.Join(root, guard.RulesFileName)+"）:")
	if !exists {
		fmt.Fprintln(w, "  （用户规则文件未创建，add 时自动创建——list 零写副作用）")
		w.Flush()
		return nil
	}
	if len(rf.UserRules) == 0 {
		fmt.Fprintln(w, "  （空）")
	}
	fmt.Fprintln(w, "  ID\t动作\t工具\t状态\t命中\t来源\t理由")
	for i := range rf.UserRules {
		r := &rf.UserRules[i]
		state := "启用"
		if !r.Usable() { // 关闭或正则编译失败（load 时已 stderr 提示）
			state = "已停用"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Kind, r.Tool, state,
			hitCountStr(counts, ok, r.ID), r.Source, truncateRunesCLI(r.Reason, 60))
	}
	if len(rf.Hints) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "恰时注入 hints: %d 条（PostToolUse 消费）\n", len(rf.Hints))
	}
	return w.Flush()
}

// truncateRunesCLI 截断中文安全（rune 级）显示用。
func truncateRunesCLI(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

func cmdRuleAdd(args []string) error {
	data, lesson, _, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	if len(pos) != 4 {
		return fmt.Errorf("用法: zb rule add <deny|ask> <bash|write|edit|any> <pattern> <reason> [--lesson N] [--data D]")
	}
	root := ruleDataRoot(data)
	rf, _, err := ruleLoadOrErr(root) // 不存在=零值起骨架（SaveRules 补版本）
	if err != nil {
		return err
	}
	if !guard.RulesFileExists(root) {
		rf.Hints = guard.SeedHints() // CLI 首建骨架与 install/serve 同口径：注入全部种子 hint（SeedHints 动态清单，第三批协调项）
	}
	id := rf.AllocateUserID() // 分配即写回 NextID 水位（修复轮 ④：remove 不回收号）
	ur := guard.UserRule{
		ID: id, Kind: pos[0], Tool: pos[1], Pattern: pos[2], Reason: pos[3],
		Enabled: true, Source: guard.RuleSourceManual, Created: nowRFC3339CLI(),
	}
	if lesson >= 0 {
		ur.LessonID = &lesson
	}
	if err := guard.ValidateUserRule(ur, rf.UserRules); err != nil {
		return fmt.Errorf("规则非法（已拒绝写入）: %w", err)
	}
	rf.UserRules = append(rf.UserRules, ur)
	if err := guard.SaveRules(root, rf); err != nil {
		return err
	}
	fmt.Printf("已新增用户规则 %s（%s/%s）→ %s\n", id, ur.Kind, ur.Tool,
		filepath.Join(root, guard.RulesFileName))
	return nil
}

// nowRFC3339CLI 时间戳（与 guard 包内部形态一致，RFC3339）。
func nowRFC3339CLI() string { return time.Now().Format(time.RFC3339) }

func cmdRuleToggle(action string, args []string) error {
	data, _, _, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("用法: zb rule enable|disable <R-*|U-*> [--data D]")
	}
	id := pos[0]
	want := action == "enable"
	root := ruleDataRoot(data)
	rf, exists, err := ruleLoadOrErr(root)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("规则文件未创建（%s），先 zb rule add 生成", filepath.Join(root, guard.RulesFileName))
	}
	if strings.HasPrefix(id, "R-") {
		if !knownBuiltinRule(id) {
			return fmt.Errorf("未知内置规则 %s（zb rule list 查看）", id)
		}
		if rf.BuiltinOverrides == nil {
			rf.BuiltinOverrides = map[string]guard.BuiltinOverride{}
		}
		rf.BuiltinOverrides[id] = guard.BuiltinOverride{Enabled: want}
	} else {
		found := false
		for i := range rf.UserRules {
			if rf.UserRules[i].ID == id {
				rf.UserRules[i].Enabled = want
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("未找到用户规则 %s（内置规则 id 以 R- 开头）", id)
		}
	}
	if err := guard.SaveRules(root, rf); err != nil {
		return err
	}
	state := "停用"
	if want {
		state = "启用"
	}
	fmt.Printf("已%s规则 %s\n", state, id)
	return nil
}

func knownBuiltinRule(id string) bool {
	for _, b := range guard.BuiltinRules() {
		if b.ID == id {
			return true
		}
	}
	return false
}

func cmdRuleRemove(args []string) error {
	data, _, _, pos, err := splitRuleArgs(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("用法: zb rule remove <U-*> [--data D]（内置规则只可 disable）")
	}
	id := pos[0]
	if strings.HasPrefix(id, "R-") {
		return fmt.Errorf("内置规则 %s 不可删除，请用 zb rule disable %s", id, id)
	}
	root := ruleDataRoot(data)
	rf, exists, err := ruleLoadOrErr(root)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("规则文件未创建（%s），无可删除规则", filepath.Join(root, guard.RulesFileName))
	}
	kept := rf.UserRules[:0]
	found := false
	for _, r := range rf.UserRules {
		if r.ID == id {
			found = true
			continue
		}
		kept = append(kept, r)
	}
	if !found {
		return fmt.Errorf("未找到用户规则 %s", id)
	}
	rf.UserRules = kept
	if err := guard.SaveRules(root, rf); err != nil {
		return err
	}
	fmt.Printf("已删除用户规则 %s\n", id)
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// mcpHitCmd 构造 MCP 调用的留痕命令面摘要（工具短名 + 命令/路径面），供
// guard-hits 审计回看（无 command/file_path 可记）。wait/batch 的
// cmd/argv/commands[].exe 同样落痕（2026-12-09 双评审 P2：被拒调用此前
// 只剩工具名，无法复盘执行了什么），各段截断后进 hits。
func mcpHitCmd(toolName string, input map[string]any) string {
	short := toolName
	if i := strings.LastIndex(short, "__"); i >= 0 {
		short = short[i+2:]
	}
	var b strings.Builder
	b.WriteString(short)
	switch short {
	case "wait":
		if s := strings.TrimSpace(mcpInputString(input, "cmd")); s != "" {
			b.WriteString(" cmd=" + truncateRunesCLI(s, 200))
			return b.String()
		}
		if argv := mcpInputStrings(input, "argv"); len(argv) > 0 {
			b.WriteString(" argv=" + truncateRunesCLI(strings.Join(argv, " "), 200))
			return b.String()
		}
	case "batch":
		var exes []string
		if v, ok := mcpInputValue(input, "commands"); ok {
			if arr, ok := v.([]any); ok {
				for _, it := range arr {
					m, ok := it.(map[string]any)
					if !ok {
						continue
					}
					if exe := strings.TrimSpace(mcpInputString(m, "exe")); exe != "" {
						exes = append(exes, exe)
					}
					if len(exes) >= 8 {
						break
					}
				}
			}
		}
		if len(exes) > 0 {
			b.WriteString(" commands=" + truncateRunesCLI(strings.Join(exes, ","), 200))
			return b.String()
		}
	}
	for _, k := range []string{"exe", "save_to", "output_path", "output", "path"} {
		if s := mcpInputString(input, k); strings.TrimSpace(s) != "" {
			b.WriteString(" " + k + "=" + s)
			break
		}
	}
	return b.String()
}

// mcpInputValue MCP tool_input 取值：执行侧 encoding/json→结构体对键名
// 大小写不敏感，留痕口径跟随（小写精确键优先，否则折叠匹配）。
func mcpInputValue(input map[string]any, key string) (any, bool) {
	if v, ok := input[key]; ok {
		return v, true
	}
	for k, v := range input {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

// mcpInputString 大小写不敏感取字符串值（缺失/类型不符=空串）。
func mcpInputString(input map[string]any, key string) string {
	v, ok := mcpInputValue(input, key)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// mcpInputStrings 大小写不敏感取字符串数组（JSON 解码的 []any 形态）。
func mcpInputStrings(input map[string]any, key string) []string {
	v, ok := mcpInputValue(input, key)
	if !ok {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// cmdHint 是 PostToolUse 恰时注入 hook 的进程壳（A8）。退出码恒 0：
// hint 是纯注入不阻断——PostToolUse 时工具已执行完，exit 2 的 block
// 语义无意义且有害（A8 查证结论 2），一切异常路径（stdin 畸形/规则文件
// 读失败/签名编译失败/JSON 构造失败/panic）同样静默 exit 0（fail-open）。
func cmdHint(args []string) int {
	return hintRun(args, os.Stdin, os.Stdout)
}

// hintWindowBytes 签名匹配窗上限（A8 契约：前 8KB 防超长输出拖慢正则）。
const hintWindowBytes = 8 * 1024

// hintRun 与进程壳分离的 IO 核（测试注入 stdin/stdout）。命中→stdout
// 单行严格 JSON {"additionalContext":"..."}（顶层键，PostToolUse 与
// UserPromptSubmit/Stop 共享注入通道，zcode.cjs:2552 实证；严格 schema
// 禁多余键）+留痕（guard-hits.jsonl，rule=H-xxx，action=hint，cmd=匹配
// 文本截 500 rune——RecordHit 内部截断）。多条命中只注入第一条（恰时
// 注入贵精不贵多，后续命中靠 zb query 指针自取）。
func hintRun(args []string, stdin io.Reader, stdout io.Writer) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open：hint 自身故障不影响会话
		}
	}()
	fs := flag.NewFlagSet("hint", flag.ContinueOnError)
	// flag 错误信息丢弃：hint 的 stdout 只承载注入 JSON，stderr 无契约
	// 作用但保持零噪声（LoadRules 的坏正则提示例外——甲侧设计，帮排查）。
	fs.SetOutput(io.Discard)
	data := fs.String("data", "", "数据根（读 guard-rules.json 与留痕，不打开库）")
	if err := fs.Parse(args); err != nil {
		return 0
	}
	if *data == "" {
		return 0 // 无数据根=无规则面（install 恒传 --data，防御直跑）
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return 0
	}
	var payload struct {
		ToolName     string          `json:"tool_name"`
		ToolResponse json.RawMessage `json:"tool_response"`
		// ToolInput 命令面匹配源（H-006）：ZCode PostToolUse stdin 是否带
		// tool_input 未核验——不带则 Command 为空串，On=command 规则永不
		// 匹配（fail-safe 静默，禁造错误注入）。
		ToolInput json.RawMessage `json:"tool_input"`
		Cwd       string          `json:"cwd"`
		// 会话标识（M3 hint 去重键）：snake/camel 双形态取数同 hookstop
		// stopEvent 口径；缺省（直跑/部分 harness 形态）不去重，宁多勿漏。
		SessionID      string `json:"session_id"`
		SessionIDCamel string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	var toolCmd struct {
		Command string `json:"command"`
	}
	if len(payload.ToolInput) > 0 {
		// 非严格解析（fail-open）：tool_input 非 Bash 形态（无 command 键）
		// 或畸形时保持空串，On=command 规则自然不命中，禁因解析失败报错。
		if err := json.Unmarshal(payload.ToolInput, &toolCmd); err != nil {
			toolCmd.Command = ""
		}
	}
	// --data 是 db 目录（与 guard/inject 同参口径），规则文件与留痕在其父
	// =数据根（与 guard-hits.jsonl 同级，B2 契约）。
	dataRoot := filepath.Dir(*data)
	text := hintResponseText(payload.ToolResponse, payload.ToolName)
	if text == "" && toolCmd.Command == "" {
		return 0 // 两面皆空=无匹配面（一面有文本仍可命中命令面规则）
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		return 0 // 规则文件缺失/坏 JSON=零值+err，fail-open 静默
	}
	// 匹配走 guard.MatchHintOn（修复轮 ⑥：复用 LoadRules 预编译缓存+8KB
	// rune 窗；H-006 起命令面规则对 tool_input.command 跑签名）；首条命中
	// 即注入。Tool 门控（H-010 起）前置过滤：Tool 非空且本次工具名不在其
	// 竖线集合内的候选剔除——防 Bash/run_script 的超时 response 误触发网络
	// 工具专属提示；滤空即无候选=MatchHintOn 自然不命中（静默）。过滤切片
	// 是结构体浅拷贝（共享预编译 compiled 指针，零重复编译），不回写 rf。
	matchRF := rf
	toolExcluded := false
	for i := range rf.Hints {
		if rf.Hints[i].Tool != "" && !guard.HintToolAllowed(rf.Hints[i].Tool, payload.ToolName) {
			toolExcluded = true
			break
		}
	}
	if toolExcluded {
		kept := make([]guard.Hint, 0, len(rf.Hints))
		for i := range rf.Hints {
			if guard.HintToolAllowed(rf.Hints[i].Tool, payload.ToolName) {
				kept = append(kept, rf.Hints[i])
			}
		}
		matchRF.Hints = kept
	}
	h, ok := guard.MatchHintOn(matchRF, text, toolCmd.Command)
	if !ok {
		return 0
	}
	// 按会话去重（M3）：每会话每条 hint 最多发射 2 次，之后静默——实测
	// 周重复注入 ~1400 次（如 H-006）是会话级噪声。状态读写全 fail-open
	//（hintdedup.go）：任何打开/解析/写错误按「未去重」照常发射，绝不
	// 阻塞 hint 或 hook 主流程；抑制=不注入不留痕（静默语义）。
	if sid := firstNonEmpty(payload.SessionID, payload.SessionIDCamel); sid != "" {
		if !hintAllowEmit(hintSeenPath(dataRoot), sid, hintDedupKey(h)) {
			return 0
		}
	}
	js, merr := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{h.Context})
	if merr != nil {
		return 0
	}
	fmt.Fprintln(stdout, string(js))
	// 留痕 project 取 payload.cwd（hint 无 --dir；cwd 缺省=空串，与
	// RecordHit 的空值语义兼容）；cmd 截断归 RecordHit（500 rune）；留痕
	// cwd 字段同记 payload.cwd 原值（T3 观测：形态溯源）。cmd 文本取命中
	// 面（On=command 记命令文本，否则记响应文本——留痕行可溯源命中面）。
	// session/dir_raw 尾参传空：hint 无锚定概念（omitempty 省略，serve 零
	// 影响）。
	hitText := text
	if h.On == guard.HintOnCommand {
		hitText = toolCmd.Command
	}
	guard.RecordHit(filepath.Join(dataRoot, guard.HitsFile),
		h.ID, "hint", nil, payload.Cwd, hitText, payload.Cwd, "", "")
	return 0
}

// hintResponseText 从 tool_response 原始 JSON 提取匹配文本（A8 查证结论 1：
// 值形态不固定——客户端 previewHookValue 按 string|任意对象 防御处理，
// 事件流常见 content 数组形态）。三态兼容：string 直接用；数组逐元素取
// .text 拼接（Anthropic/MCP content 形态）；对象先取 content[].text 再取
// stdout/stderr，全空兜底整体 JSON 序列化（结构化字段仍可能含可匹配文本）。
// 兜底例外：Edit/Write 的成功响应是无上述字段的结构化对象（originalFile/
// newString/structuredPatch 等全文字段），整体序列化会让文件全文进 8KB
// 匹配窗（12-06 审计：Win 31.5% hint 误命中即此）——这两类工具对象形态
// 一律不兜底（失败响应是 string 形态，走第一支不受影响）。
func hintResponseText(rr json.RawMessage, toolName string) string {
	if len(rr) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(rr, &s); err == nil {
		return s
	}
	var arr []map[string]any
	if err := json.Unmarshal(rr, &arr); err == nil {
		return contentTexts(arr)
	}
	var obj map[string]any
	if err := json.Unmarshal(rr, &obj); err != nil {
		return string(rr) // 非法嵌套形态兜底：原文给正则（不命中即静默）
	}
	if cs, ok := obj["content"].([]any); ok {
		texts := make([]map[string]any, 0, len(cs))
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok {
				texts = append(texts, m)
			}
		}
		if t := contentTexts(texts); t != "" {
			return t
		}
	}
	var b strings.Builder
	for _, k := range []string{"stdout", "stderr"} {
		if v, ok := obj[k].(string); ok && v != "" {
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	if isEditLikeTool(toolName) {
		return "" // Edit/Write 成功对象响应：全文进匹配窗=hint 误命中源，不兜底
	}
	// 无已知字段：整体序列化兜底（key 名本身也参与签名匹配）。
	out, err := json.Marshal(obj)
	if err != nil {
		return string(rr)
	}
	return string(out)
}

// isEditLikeTool 判定是否 Edit/Write 系工具（客户端大小写两种形态都有，
// 统一小写比较；空白容错）。
func isEditLikeTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "edit", "write":
		return true
	}
	return false
}

// contentTexts 拼接 content 数组各元素的 text 字段（跳过 image 等非文本块）。
func contentTexts(items []map[string]any) string {
	var b strings.Builder
	for _, it := range items {
		if t, ok := it["text"].(string); ok && t != "" {
			b.WriteString(t)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func cmdQuery(args []string) error {
	fs := flag.NewFlagSet("query", flag.ExitOnError)
	kind := fs.String("kind", "", "lesson|knowledge")
	q := fs.String("q", "", "查询词")
	data := dataFlag(fs)
	full := fs.Bool("full", false, "knowledge 输出全文")
	limit := fs.Int("limit", 0, "返回条数上限（默认 20，最大 100；0=用默认；命中更多时截断并提示）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *kind == "" || *q == "" {
		return fmt.Errorf("--kind 与 --q 必填")
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	return query.Run(s, *kind, *q, *full, *limit, os.Stdout)
}

// cmdServe 起 zb serve：MCP stdio（stdin/stdout ndjson）+ 同进程 HTTP 127.0.0.1。
// stdout 只承载 MCP 协议；运行日志一律 stderr。serve 模式只读库。
func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	data := dataFlag(fs)
	// v5：默认 7900 固定（禁探测漂移）；被占时 serve 降级 MCP-only 并警告。
	// 四修复：默认口被占改为后台每 30s 重试抢回（抢到才起 HTTP+scheduler=leader）。
	port := fs.Int("port", httpapi.DefaultPort, fmt.Sprintf("HTTP 端口（默认 %d 固定；默认口被占则降级 MCP-only 并每 30s 自动重试抢回，显式指定其他端口被占则退出；0=内核临时端口仅测试用）", httpapi.DefaultPort))
	portFile := fs.String("port-file", "", "端口文件路径（默认 ~/.zcode/zb.port；token 写同目录 zb.token）")
	schedule := fs.String("schedule", "08:30", "每日 analyze 兜底触发时刻 HH:MM（本地时区；空串=禁用；亦支持 HH:MM:SS 秒粒度）")
	// MCP 工具白名单（2026-11-20）：给只需部分能力的客户端收敛常驻工具面
	// 与权限面；不传/空/all=全量 13 工具（ZCode install 注册的 `serve --data`
	// 零改动）。ZB_MCP_TOOLS 环境变量兜底（flag 优先，供只能配 env 的客户端）。
	toolsSpec := fs.String("tools", "", "MCP 工具白名单（逗号分隔；空/all=全量；未知工具名启动报错并列合法名）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *toolsSpec == "" {
		*toolsSpec = os.Getenv("ZB_MCP_TOOLS")
	}
	enabledTools, err := mcp.ParseToolSet(*toolsSpec)
	if err != nil {
		return err
	}
	// 子代理 tools 启动对账（漂移自愈主路径）：按 config 的 mcp.servers.exa
	// 现状收敛 scout/architect tools 行的 exa 引用——install 尾部与 UI 保存
	// 两个触发点之外的兜底（换机 config 变化/手工改 agents 均可能漂移）。
	// 修复的是下一会话：ZCode 不热加载 agent 定义，本会话派发快照已固化。
	// fail-open：读失败仅 stderr 警告不阻断 serve；幂等目标态不写盘
	//（syncAgentFileTools 内建守卫，多 serve 并发启动不放大写竞态）；成功静默。
	if homeAbs, herr := absHome(""); herr != nil {
		fmt.Fprintf(os.Stderr, "zb serve: 子代理 tools 对账跳过（解析 home 失败）: %v\n", herr)
	} else {
		if _, serr := httpapi.SyncAgentToolsForInstall(homeAbs); serr != nil {
			fmt.Fprintf(os.Stderr, "zb serve: 子代理 tools 对账 WARN %v（不阻断 serve）\n", serr)
		}
		// 副本同步（2026-11-29）：用户改完源 agent 重启 ZCode → 新 serve 拉起
		// 时先把所有对比副本的正文/其余 frontmatter 跟上（幂等；多 serve 并发
		// 启动靠原子写与同内容跳过自愈）。任何错误只 stderr 一行，绝不阻塞
		// serve（fail-open——同步失败只是副本落后，重启可再试）。
		if res, aerr := agentdef.Sync(agentdef.Dir(homeAbs)); aerr != nil {
			fmt.Fprintf(os.Stderr, "zb: agent sync: %v\n", aerr)
		} else if len(res.Changed) > 0 {
			fmt.Fprintf(os.Stderr, "zb: agent sync 已同步 %d 个副本: %s（重启 ZCode 后生效）\n",
				len(res.Changed), strings.Join(res.Changed, ", "))
		}
	}
	// 非法 spec 启动即报错（用户输入错误应 fail-fast，而非静默无调度）。
	if *schedule != "" {
		if _, _, _, err := serve.ParseSchedule(*schedule); err != nil {
			return err
		}
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	dbPath, err := defaultZCodeDB()
	if err != nil {
		return err
	}
	// ops 定时整理任务：目录布局取数据根（--data 的父目录，与 backup/
	// 同级）；Runner 与 scheduler/httpapi 共享同一实例（占坑互斥）。
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	opsRunner := ops.NewRunner(ops.NewDirs(filepath.Dir(dataAbs)), dbPath)
	// 统计快照数据源：zkb-index.db 路径（store 同款文件名常量；只读打开）。
	opsRunner.IndexDB = filepath.Join(dataAbs, store.IndexDBFile)
	sched := &serve.Scheduler{
		Spec: *schedule, DataDir: *data, ZCodeDB: dbPath,
		ClusterMin: 3, Store: s, Runner: analyze.Run,
		OpsRunner: opsRunner, IncrRunner: analyze.Run,
	}
	// 台账提交事件补记（REQ-019）：httpapi.New 在 startHTTP 里、监听绑定成功
	// 后才调用，借此在 HTTP 起来后对 serve 所在项目根异步补一次；不阻塞启动，
	// 幂等（meta.backfill_head），失败只 stderr 一行。
	backfillOpt := httpapi.Option(func(*httpapi.API) {
		go func() {
			root, gerr := os.Getwd()
			if gerr != nil {
				fmt.Fprintf(os.Stderr, "zb serve: 补记提交事件跳过（取当前目录失败）: %v\n", gerr)
				return
			}
			backfillLedgerCommitEvents(*data, root)
		}()
	})
	// 会话页统计缓存预热（2027-01-01）：serve 起来即后台算一遍 /api/ops/stats
	// session 视图（全库聚合 1.4~6s），早到的首个页面请求等待同一次计算而
	// 不是再算第二次；配合 httpapi 的 stale-while-revalidate，后续过期请求
	// 毫秒级返回旧值并后台刷新。
	return serve.Run(s, *port, *portFile, sched, enabledTools, httpapi.WithOps(opsRunner.Dirs, opsRunner),
		backfillOpt, httpapi.WithStatsPrewarm())
}

// cmdOpsExport 增量导出整理任务输入（headless agent 的 input.json）：
// 只读 ZCode db，导 since 后新会话+每日汇总到 --out（原子写）。--task=tune
// 时额外附 tune 节（agents/skills 清单目录经 --agents-dir/--skills-dir
// 注入，缺省不附该两子节）。
func cmdOpsExport(args []string) error {
	fs := flag.NewFlagSet("ops-export", flag.ExitOnError)
	sinceS := fs.String("since", "", "起始时刻 RFC3339（本地时区；缺省=now-24h）")
	out := fs.String("out", "", "输出 JSON 路径（必填）")
	task := fs.String("task", ops.TaskIntegrate, "任务名（integrate|tune；tune 附 tune 节）")
	zcodeDB := fs.String("zcode-db", "", "ZCode db.sqlite 路径（缺省 ~/.zcode/cli/db/db.sqlite，mode=ro 只读）")
	indexDB := fs.String("index-db", "", "zkb-index.db 路径（P5 统计快照数据源，mode=ro 只读；缺省=不附 statistics 节）")
	agentsDir := fs.String("agents-dir", "", "agents 定义目录（仅 tune：附清单子节）")
	skillsDir := fs.String("skills-dir", "", "skills 目录（仅 tune：附清单子节）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("--out 必填")
	}
	if *task != ops.TaskIntegrate && *task != ops.TaskTune {
		return fmt.Errorf("--task 须为 %s 或 %s", ops.TaskIntegrate, ops.TaskTune)
	}
	dbPath := *zcodeDB
	if dbPath == "" {
		var err error
		dbPath, err = defaultZCodeDB()
		if err != nil {
			return err
		}
	}
	until := time.Now()
	since := until.Add(-24 * time.Hour)
	if *sinceS != "" {
		t, err := time.ParseInLocation(time.RFC3339, *sinceS, time.Local)
		if err != nil {
			return fmt.Errorf("--since: %w", err)
		}
		since = t
	}
	tp := ops.TunePaths{AgentsDir: *agentsDir, SkillsDir: *skillsDir}
	if err := ops.RunExport(dbPath, *indexDB, *task, since, until, *out, tp); err != nil {
		return err
	}
	fmt.Printf("ops-export 完成: %s（窗口 %s → %s）\n", *out,
		since.Format("2006-01-02 15:04"), until.Format("2006-01-02 15:04"))
	return nil
}

// defaultZCodeDB 解析 ZCode db.sqlite 缺省路径（analyze 与 serve scheduler 共用）。
func defaultZCodeDB() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".zcode", "cli", "db", "db.sqlite"), nil
}

// cmdSyncApply 双机增量同步：git pull 后 changelog 领先本地库，重放缺失/
// 陈旧事件。冲突 fail-closed——清单输出 stderr 且零写入、exit 1。
func cmdSyncApply(args []string) error {
	fs := flag.NewFlagSet("sync-apply", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	events, err := s.ReadEvents()
	if err != nil {
		return err
	}
	if len(events) == 0 {
		fmt.Println("changelog 为空：无事件可同步。")
		return nil
	}
	rep, err := s.SyncApply(events)
	if err != nil {
		return err
	}
	for _, c := range rep.Conflicts {
		fmt.Fprintf(os.Stderr, "冲突 %s: 库=%s changelog=%s（%s）——建议人工裁决后再同步\n",
			c.EntryID, c.DBHash, c.LogHash, c.Reason)
	}
	if len(rep.Conflicts) > 0 {
		return fmt.Errorf("sync-apply: 检测到 %d 条冲突，未写入任何数据", len(rep.Conflicts))
	}
	fmt.Printf("sync-apply 完成: 应用 %d 条 / 跳过 %d 条（已最新）/ 冲突 0 条\n",
		rep.Applied, rep.Skipped)
	return nil
}

// cmdAnalyze 跑一次分析窗口：只读解析 ZCode db.sqlite，写 zkb 运行数据
// （usage_snapshot/daily_report/session_cache 幂等覆盖 + T6 错误签名聚类
// candidate upsert），stdout 打印窗口摘要。
func cmdAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ExitOnError)
	sinceS := fs.String("since", "", "起始日期 YYYY-MM-DD（本地日界，含；缺省=昨天）")
	untilS := fs.String("until", "", "结束日期 YYYY-MM-DD（排他上界；缺省=今天）")
	backfill := fs.Bool("backfill", false, "未显式给 --since 时，起点改取 ZCode db 最早数据日（回填历史空档；幂等可重跑）")
	zcodeDB := fs.String("zcode-db", "", "ZCode db.sqlite 路径（缺省 ~/.zcode/cli/db/db.sqlite，mode=ro 只读）")
	clusterMin := fs.Int("cluster-min", 3, "错误签名聚类入簇阈值（同签名出现次数≥此值才生成 candidate；≥1）")
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	// dbPath 先于 since 解析：--backfill 的缺省起点需查 ZCode db MIN(started_at)
	dbPath := *zcodeDB
	var err error
	if dbPath == "" {
		if dbPath, err = defaultZCodeDB(); err != nil {
			return err
		}
	}
	today := time.Now()
	until := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.Local)
	since := until.AddDate(0, 0, -1)
	if *sinceS != "" {
		if since, err = time.ParseInLocation("2006-01-02", *sinceS, time.Local); err != nil {
			return fmt.Errorf("--since: %w", err)
		}
	} else if *backfill {
		if since, err = analyze.MinStartedAtDate(dbPath); err != nil {
			return fmt.Errorf("--backfill: %w", err)
		}
	}
	if *untilS != "" {
		if until, err = time.ParseInLocation("2006-01-02", *untilS, time.Local); err != nil {
			return fmt.Errorf("--until: %w", err)
		}
	}
	res, err := analyze.Run(analyze.Options{
		Since: since, Until: until, ZCodeDB: dbPath, DataDir: *data, ClusterMin: *clusterMin})
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	if *backfill {
		// M1 耗时明细全量回填（幂等可重跑）：ZCode db 现存全量镜像进
		// zkb-latency.db——全窗重拉（latencyBackfillFn 缺省 SyncFull），不走
		// 水位增量：SyncAll 只补水位之后的行，增量水位永久漏掉的迟插入行
		// （长回合 started_at 早于水位，见 latency 包注释）回填不回来
		// （2026-11-26 前此处直调 SyncAll=名为全量实为增量）。显式 CLI
		// 操作 fail-closed：失败即整体报错。
		st, err := store.OpenLatency(*data)
		if err != nil {
			return fmt.Errorf("打开耗时明细库: %w", err)
		}
		defer st.Close()
		lstats, err := latencyBackfillFn(dbPath, *data, st)
		if err != nil {
			return fmt.Errorf("耗时明细同步: %w", err)
		}
		fmt.Printf("latency 同步完成: turns=%d models=%d tools=%d\n",
			lstats.Turns, lstats.Models, lstats.Tools)
	}
	return nil
}

// latencySyncFn 耗时明细同步签名（latency.SyncAll/SyncFull 同形）。
type latencySyncFn func(zcodeDB, dataDir string, st *store.LatencyStore) (latency.Stats, error)

// latencyBackfillFn 是 analyze --backfill 末段耗时明细同步的注入点（包级
// 函数变量，injectFn 同款命名；测试替换为记录器断言「--backfill 才同步」）：
// 缺省 latency.SyncFull——全窗重拉、不按水位裁剪。禁回退成 SyncAll（水位
// 增量，补不回迟插入行；analyze_backfill_test.go 行为层守卫）。
var latencyBackfillFn latencySyncFn = latency.SyncFull

// cmdReviewCandidates 打印未处理 candidate 的材料包文本（编号建议/签名/
// 代表 error/出现会话/当前 draft），供 agent 消费；纯输出零 LLM 调用。
func cmdReviewCandidates(args []string) error {
	fs := flag.NewFlagSet("review-candidates", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	cands, err := s.ListCandidates(store.CandStatusCandidate)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		fmt.Println("无待处理 candidate（zb analyze 聚类产出后在此呈现）。")
	}
	nextRef, err := s.NextLessonRef()
	if err != nil {
		return err
	}
	for _, c := range cands {
		var d store.CandidateDraft
		if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
			return fmt.Errorf("candidate %d draft 非法 JSON: %w", c.ID, err)
		}
		fmt.Println("========================================")
		fmt.Printf("candidate #%d（建议编号 %s，建议分片 %s）\n", c.ID, nextRef, d.SuggestedShard)
		fmt.Printf("签名: %s\n", c.Signature)
		fmt.Printf("代表 error: %s\n", d.Representative)
		fmt.Printf("出现 %d 次，会话 %d 个: %s\n", d.Count, len(d.Sessions), strings.Join(d.Sessions, ", "))
		fmt.Printf("时间线: %s ~ %s\n", d.FirstSeen, d.LastSeen)
		out, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return err
		}
		fmt.Printf("当前 draft:\n%s\n", string(out))
	}
	fmt.Println("========================================")
	fmt.Println("将上述材料交给 ZCode 会话提炼三段式后，用 /kb 页入库或 zb add")
	return nil
}

func cmdRebuild(args []string) error {
	fs := flag.NewFlagSet("rebuild", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 缺省数据根（未显式 --data）时 .bak 集中留档到 <root>/backup；显式
	// --data 时原位留档（dataDir 内）——自定义布局/测试假根不越权写默认
	// 数据根所在的盘符根。
	explicitData := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "data" {
			explicitData = true
		}
	})
	backupDir := ""
	if !explicitData {
		backupDir = paths.BackupDir()
	}
	applied, err := store.BuildFromChangelog(*data, backupDir)
	if err != nil {
		return err
	}
	if backupDir == "" {
		backupDir = *data
	}
	fmt.Printf("rebuild 完成: 从 changelog 重放 %d 条事件（add/update/delete 全支持；旧库文件已留档 %s/*.bak-<时间戳>）\n", applied, backupDir)
	return nil
}

// homeFlag 构造 --home flag（缺省 = os.UserHomeDir；测试/CI 显式传假根，
// 环境改动型测试零真实环境约束）。
func homeFlag(fs *flag.FlagSet) *string {
	return fs.String("home", "", "用户主目录（缺省 ~；写 <home>/.zcode/cli/config.json）")
}

// absHome 解析 home 缺省与绝对化。
func absHome(home string) (string, error) {
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Abs(home)
}

// absExe 返回本 exe 绝对路径（hook/MCP 注册与归属判据）。
func absExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(exe)
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	home := homeFlag(fs)
	data := dataFlag(fs)
	noHookStop := fs.Bool("no-hook-stop", false, "不注册 Stop 自动续接点 hook（并移除本 exe 已有注册）；默认注册")
	if err := fs.Parse(args); err != nil {
		return err
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		return err
	}
	exeAbs, err := absExe()
	if err != nil {
		return err
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	rep, err := cliops.InstallWith(homeAbs, exeAbs, dataAbs, cliops.InstallOpts{NoHookStop: *noHookStop})
	if err != nil {
		return err
	}
	stateMark := map[string]string{
		"registered": "注册 ✓", "updated": "已更新 ✓", "exists": "已存在跳过 ✓",
		"disabled": "已按 --no-hook-stop 移除 ✓",
	}
	fmt.Printf("hook 注册: %s（SessionStart → %s inject）\n", stateMark[rep.HookState], exeAbs)
	fmt.Printf("hook 注册: %s（PreToolUse → %s guard 围栏：deny 危险命令；项目内/白名单免审批（allow 决策）；项目外主会话 ask 弹窗（引擎补丁默认 1 分钟超时自动拒绝）/子会话直接拒绝（2026-11-15 三策））\n", stateMark[rep.PreToolUseState], exeAbs)
	fmt.Printf("hook 注册: %s（PostToolUse → %s posttool 五合一：hint 恰时注入+steer 运行中插话+stale 漂移警示+双派提醒+敏感面提醒，单进程 1×孵化）\n", stateMark[rep.PostToolUseState], exeAbs)
	fmt.Printf("hook 注册: %s（PostToolUseFailure → %s posttool：工具失败时 ZCode 只发本事件不发 PostToolUse；posttool 按事件名分流，hint 把错误文本落成提示）\n", stateMark[rep.PostToolUseFailureState], exeAbs)
	fmt.Printf("hook 注册: %s（UserPromptSubmit → %s steer 防重拦截：已注入留言的重复派发直接拦下）\n", stateMark[rep.UserPromptSubmitSteerState], exeAbs)
	// 退役挂点清理观测（2026-11-26 缓存提醒/上下文守卫退役）：install 清掉
	// UserPromptSubmit 上本 exe 的 stale/ctxguard 存量注册时操作面须知晓
	//（零清理不打印）；注册在启动时读取，须重启 ZCode 才不再孵化旧挂点。
	if rep.RetiredPromptHooksRemoved > 0 {
		fmt.Printf("退役挂点清理: %d 条（UserPromptSubmit 的 stale/ctxguard 存量注册；重启 ZCode 生效）\n", rep.RetiredPromptHooksRemoved)
	}
	fmt.Printf("hook 注册: %s（Stop → %s hook-stop：末段交付守卫双门+ledger 缺口提醒+机械态 checkpoint 自动落库（挂链提醒已退役））\n", stateMark[rep.HookStopState], exeAbs)
	if rep.HintsSeeded {
		fmt.Printf("hint 种子: 已写入 %s（%d 条常见错误/纪律签名；文件已存在时不重复注入）\n",
			filepath.Join(filepath.Dir(dataAbs), "guard-rules.json"), len(guard.SeedHints()))
	}
	// 幂等补种观测：升级场景已有 guard-rules.json 时按 ID 差集补新种子
	//（差集空不写盘，此行恒不出现）。
	if len(rep.HintsBackfilled) > 0 {
		fmt.Printf("hint 种子: 按 ID 补齐 %s（自定义条目与 disable 态保留：%s）\n",
			strings.Join(rep.HintsBackfilled, ","),
			filepath.Join(filepath.Dir(dataAbs), "guard-rules.json"))
	}
	// 签名升级观测：已存在条目旧版签名/文案漂移被代码种子覆盖自愈。
	if len(rep.HintsUpgraded) > 0 {
		fmt.Printf("hint 种子: 签名升级 %s（旧版漂移以代码种子为准；disable 态不动：%s）\n",
			strings.Join(rep.HintsUpgraded, ","),
			filepath.Join(filepath.Dir(dataAbs), "guard-rules.json"))
	}
	// 坏文件观测（fail-open 不阻断 install，但补种未发生须让操作面知晓）。
	if rep.HintsRulesBroken {
		fmt.Printf("hint 种子: WARN %s 损坏，本次跳过补种且未覆盖原文件\n",
			filepath.Join(filepath.Dir(dataAbs), "guard-rules.json"))
	}
	// 重复条目收敛观测：install 清掉指向本 exe 的重复 PreToolUse 注册时
	//（防双注入），操作面须知晓收敛发生（零收敛不打印）。
	if rep.PreToolUseDupRemoved > 0 {
		fmt.Printf("hook 收敛: PreToolUse 收敛指向本 exe 的重复条目 %d 条\n", rep.PreToolUseDupRemoved)
	}
	fmt.Printf("MCP 注册: %s（mcp.servers.zb → %s serve）\n", stateMark[rep.MCPState], exeAbs)
	if rep.RemovedStaleHooks > 0 || rep.RemovedStaleServers > 0 {
		fmt.Printf("旧路径注册清理: hook %d 条、MCP server %d 个（防双注入）\n", rep.RemovedStaleHooks, rep.RemovedStaleServers)
	}
	if rep.BridgeRefreshed > 0 {
		fmt.Printf("桥接条目: 刷新 %d 个的 command → %s（重启 ZCode 生效）\n", rep.BridgeRefreshed, exeAbs)
	}
	// 子代理 tools 自适应（搜索 key 配置轮）：按 config.json 现状
	//（mcp.servers.exa 条目存在=启用，不深查 headers——Authorization 等
	// 变体注册不误剔）定点增删 scout/architect 的 exa 引用——新机无
	// 注册自动剔除（防子代理派发即拒 Required MCP tool not available），
	// 本机已配置保持能力。config 读失败=不确定态 WARN 跳过同步（不动
	// agents 文件）；同步失败 fail-open 不阻断 install（下次 install/UI
	// 保存可重试）。
	if exaOn, serr := httpapi.SyncAgentToolsForInstall(homeAbs); serr != nil {
		fmt.Printf("子代理 tools 同步: WARN %v（不阻断 install）\n", serr)
	} else if exaOn {
		fmt.Println("子代理 tools 同步: scout/architect 含 Exa 引用（本机已配置 Exa）")
	} else {
		fmt.Println("子代理 tools 同步: scout/architect 已剔除 Exa 引用（本机无 Exa 注册）")
	}
	fmt.Printf("配置写入: %s（数据目录 %s）\n", rep.ConfigPath, rep.DataDir)
	// 未显式 --data（=用默认数据根）时，装机即预建数据根两目录（db/backup，
	// 幂等 0755）——"数据根首次自动创建"在此兑现；显式 --data 的
	// 目录归调用方管，不越权另建默认根。
	explicitData := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "data" {
			explicitData = true
		}
	})
	if !explicitData {
		if err := paths.EnsureTree(); err != nil {
			return fmt.Errorf("预建数据根目录: %w", err)
		}
		fmt.Println("数据根已就绪（db/backup），重启 ZCode 生效（hook/MCP 注册在启动时读取）。")
		return nil
	}
	fmt.Println("重启 ZCode 生效（hook/MCP 注册在启动时读取）。")
	return nil
}

func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	home := homeFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		return err
	}
	exeAbs, err := absExe()
	if err != nil {
		return err
	}
	rep, err := cliops.Uninstall(homeAbs, exeAbs)
	if err != nil {
		return err
	}
	if !rep.Existed {
		fmt.Printf("config.json 不存在（%s），无需卸载\n", rep.ConfigPath)
		return nil
	}
	fmt.Printf("hook 移除: %s\n", yesNo(rep.HookRemoved))
	fmt.Printf("围栏 hook 移除: %s\n", yesNo(rep.PreToolUseRemoved))
	fmt.Printf("注入 hook 移除: %s\n", yesNo(rep.PostToolUseRemoved))
	fmt.Printf("工具失败提示 hook 移除: %s\n", yesNo(rep.PostToolUseFailureRemoved))
	fmt.Printf("防重拦截 hook 移除: %s\n", yesNo(rep.UserPromptSubmitRemoved))
	fmt.Printf("自动续接点 hook 移除: %s\n", yesNo(rep.HookStopRemoved))
	fmt.Printf("MCP 移除: %s\n", yesNo(rep.MCPRemoved))
	fmt.Println("重启 ZCode 生效。")
	return nil
}

func yesNo(b bool) string {
	if b {
		return "✓"
	}
	return "—（无本 exe 注册）"
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	home := homeFlag(fs)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		return err
	}
	exeAbs, err := absExe()
	if err != nil {
		return err
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	rep := cliops.Doctor(homeAbs, dataAbs, exeAbs)
	for _, line := range rep.Lines() {
		fmt.Println(line)
	}
	if code := rep.ExitCode(); code != 0 {
		return fmt.Errorf("doctor 存在 FAIL 项（exit %d）", code)
	}
	return nil
}

// cmdBridge 是 `zb bridge` 子命令族入口：无二级词（或直接给 flag）=运行
// stdio 桥接进程（ZCode 按 config.json 条目拉起）；adopt/detach/status
// 维护 mcp.servers.<name>。退出码 0/1/2 自理。
func cmdBridge(args []string) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cmdBridgeRun(args)
	}
	switch args[0] {
	case "adopt":
		return cmdBridgeAdopt(args[1:])
	case "detach":
		return cmdBridgeDetach(args[1:])
	case "status":
		return cmdBridgeStatus(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "未知 bridge 子命令: %s（可用: adopt/detach/status；无子命令=运行 stdio 桥接）\n", args[0])
		return 2
	}
}

// cmdBridgeRun 运行 stdio 桥接（--data/--name 与 dataFlag 口径一致）。
func cmdBridgeRun(args []string) int {
	fs := flag.NewFlagSet("bridge", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	data := dataFlag(fs)
	name := fs.String("name", "", "上游服务器名（与 config.json 的 mcp.servers 键一致，如 exa）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(fs.Args()) > 0 {
		fmt.Fprintf(os.Stderr, "zb bridge: 未识别的参数: %s（先运行 zb bridge adopt <name>）\n", strings.Join(fs.Args(), " "))
		return 2
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb bridge: 解析 --data 失败: %v\n", err)
		return 2
	}
	return mcpbridge.RunFromEnv(context.Background(), os.Stdin, os.Stdout, os.Stderr, dataAbs, *name)
}

// takeBridgeName 取出 bridge 子命令的位置参数 <name>（允许放在 flag 前；
// flag 包遇到首个非 flag 即停止解析，故名字必须先摘出来）。args 首元素
// 是 flag 时返回空名，由调用方在 fs.Parse 后用 fs.Arg(0) 兜底（支持
// `status --home H exa` 这种 flag 在前的写法）。
func takeBridgeName(args []string) (name string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// cmdBridgeAdopt 把 mcp.servers.<name> 从 http 形态切到桥接形态。
func cmdBridgeAdopt(args []string) int {
	fs := flag.NewFlagSet("bridge adopt", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	home := homeFlag(fs)
	data := dataFlag(fs)
	name, rest := takeBridgeName(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if name == "" {
		if fs.NArg() == 1 {
			name = fs.Arg(0)
		} else {
			fmt.Fprintln(os.Stderr, "用法: zb bridge adopt <name> [--home H] [--data D]")
			return 2
		}
	} else if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zb bridge adopt <name> [--home H] [--data D]")
		return 2
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析用户主目录: %v\n", err)
		return 1
	}
	exeAbs, err := absExe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 exe 路径: %v\n", err)
		return 1
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 --data: %v\n", err)
		return 1
	}
	cfgPath := cliops.ConfigPath(homeAbs)
	prior := ""
	if list, serr := cliops.BridgeStatuses(cfgPath, exeAbs, dataAbs); serr == nil {
		for _, st := range list {
			if st.Name == name {
				prior = st.State
			}
		}
	}
	changed, err := cliops.BridgeAdopt(cfgPath, exeAbs, dataAbs, name)
	if err != nil {
		if errors.Is(err, cliops.ErrBridgeEntryNotFound) {
			fmt.Fprintf(os.Stderr, "ERROR: mcp.servers.%s 不存在（先配置该 server 再 adopt）\n", name)
			return 1
		}
		fmt.Fprintf(os.Stderr, "ERROR: 切换 mcp.servers.%s 为桥接形态: %v\n", name, err)
		return 1
	}
	// 三种情况分开说：新切换 / 已桥接且刷新了 exe/数据目录 / 已桥接且无需写盘。
	switch {
	case prior == "bridged" && changed:
		fmt.Printf("mcp.servers.%s 已刷新 exe/数据目录（command → %s；重启 ZCode 生效；缓存预热结果见 stderr）\n", name, exeAbs)
	case prior == "bridged":
		fmt.Printf("mcp.servers.%s 已是桥接形态且 exe/数据目录均为最新（无需写盘）\n", name)
	default:
		fmt.Printf("mcp.servers.%s 已切换为桥接形态（command → %s；重启 ZCode 生效；缓存预热结果见 stderr）\n", name, exeAbs)
	}
	return 0
}

// cmdBridgeDetach 从 env.ZB_BRIDGE_ORIGINAL 还原 adopt 前的条目。
func cmdBridgeDetach(args []string) int {
	fs := flag.NewFlagSet("bridge detach", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	home := homeFlag(fs)
	name, rest := takeBridgeName(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if name == "" {
		if fs.NArg() == 1 {
			name = fs.Arg(0)
		} else {
			fmt.Fprintln(os.Stderr, "用法: zb bridge detach <name> [--home H]")
			return 2
		}
	} else if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zb bridge detach <name> [--home H]")
		return 2
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析用户主目录: %v\n", err)
		return 1
	}
	changed, err := cliops.BridgeDetach(cliops.ConfigPath(homeAbs), name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 还原 mcp.servers.%s: %v\n", name, err)
		return 1
	}
	if changed {
		fmt.Printf("mcp.servers.%s 已还原为 adopt 前的条目（重启 ZCode 生效）\n", name)
	} else {
		fmt.Printf("mcp.servers.%s 无需还原（条目不存在或不是桥接形态）\n", name)
	}
	return 0
}

// bridgeStatusJSON 是 `zb bridge status` 的单行输出形状（CacheAge 转毫秒）。
type bridgeStatusJSON struct {
	Name           string `json:"name"`
	State          string `json:"state"`
	ExePath        string `json:"exePath,omitempty"`
	ExeExists      bool   `json:"exeExists"`
	CommandMatches bool   `json:"commandMatches"`
	CacheAgeMS     int64  `json:"cacheAgeMs"`
}

// cmdBridgeStatus 打印各 server 的桥接状态（单行 JSON；可选 name 过滤）。
func cmdBridgeStatus(args []string) int {
	fs := flag.NewFlagSet("bridge status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	home := homeFlag(fs)
	data := dataFlag(fs)
	name, rest := takeBridgeName(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if name == "" {
		switch fs.NArg() {
		case 0:
		case 1:
			name = fs.Arg(0)
		default:
			fmt.Fprintln(os.Stderr, "用法: zb bridge status [name] [--home H] [--data D]")
			return 2
		}
	} else if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "用法: zb bridge status [name] [--home H] [--data D]")
		return 2
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析用户主目录: %v\n", err)
		return 1
	}
	exeAbs, err := absExe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 exe 路径: %v\n", err)
		return 1
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 --data: %v\n", err)
		return 1
	}
	list, err := cliops.BridgeStatuses(cliops.ConfigPath(homeAbs), exeAbs, dataAbs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 读取桥接状态: %v\n", err)
		return 1
	}
	if name != "" {
		selected := make([]cliops.BridgeStatus, 0, 1)
		for _, st := range list {
			if st.Name == name {
				selected = append(selected, st)
			}
		}
		if len(selected) == 0 {
			selected = append(selected, cliops.BridgeStatus{Name: name, State: "absent"})
		}
		list = selected
	}
	out := make([]bridgeStatusJSON, 0, len(list))
	for _, st := range list {
		out = append(out, bridgeStatusJSON{
			Name:           st.Name,
			State:          st.State,
			ExePath:        st.ExePath,
			ExeExists:      st.ExeExists,
			CommandMatches: st.CommandMatches,
			CacheAgeMS:     st.CacheAge.Milliseconds(),
		})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 序列化桥接状态: %v\n", err)
		return 1
	}
	fmt.Println(string(raw))
	return 0
}

func cmdUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	data := dataFlag(fs)
	portFile := fs.String("port-file", "", "端口文件路径（默认 ~/.zcode/zb.port，与 serve 一致）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	// Ctrl-C/SIGTERM → close(quit)：UI 前台挂住期间唯一的退出路径，
	// 退出时杀临时 serve 子进程。quit 的关闭者唯一（信号 goroutine），
	// 防 double-close；UI 返回后进程即将结束，挂着的接收 goroutine 无碍。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	quit := make(chan struct{})
	go func() {
		<-sig
		close(quit)
	}()
	return cliops.UI(cliops.UIOptions{
		DataDir:  dataAbs,
		PortFile: *portFile,
		Quit:     quit,
	})
}

func cmdAdd(args []string) error {
	fs := flag.NewFlagSet("add", flag.ExitOnError)
	data := dataFlag(fs)
	tags := fs.String("tags", "", "受控标签（逗号分隔，zb tags 查词表；空=通用恒注入）")
	basic := fs.Bool("basic", false, "基础席标志（注入排序第一键，库小时保底）")
	pending := fs.Bool("pending", false, "入待审队列（candidate，/kb 终审后入库）而非直接入库；--tags 含 wontfix 时仍直入库（已知问题）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 5 {
		return fmt.Errorf("add 需要 5 个位置参数: <shard> <date> <summary> <root_cause> <fix>（得到 %d 个）", len(rest))
	}
	shard, date, summary, rootCause, fix := rest[0], rest[1], rest[2], rest[3], rest[4]
	if *pending {
		if *basic {
			return fmt.Errorf("--pending 与 --basic 互斥（candidate 无 basic 维度，入库人审时再定）")
		}
		// 校验/平台前缀补齐/查重三态/构造 candidate 全在共用通道，此处零复制。
		return addPending(*data, shard, date, summary, rootCause, fix, *tags)
	}
	if !store.LessonShards[shard] {
		return fmt.Errorf("shard %q 不在白名单（general/cpp/windows/toolchain/zcode/experiment）", shard)
	}
	if summary == "" || rootCause == "" || fix == "" {
		return fmt.Errorf("summary/root_cause/fix 三者必填非空")
	}
	if err := rejectNewlines(date, summary, rootCause, fix, *tags); err != nil {
		return err
	}
	dateNorm, ok := parser.ParseLessonDate(date, time.Now())
	if !ok {
		return fmt.Errorf("date %q 非法（须 MM-DD 或 YYYY-MM-DD）", date)
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	// 受控校验 fail-closed：未知 slug 拒绝执行（须在库开后查 tag 表）。
	if err := s.ValidateTags(*tags); err != nil {
		return err
	}
	ref, err := s.NextLessonRef()
	if err != nil {
		return err
	}
	// 条目行 = 5 字段 " | " 拼接，字段内竖线转义 \|（与 lessons 旧体系逐字兼容）。
	// tags 是叠加维度，禁入 body（条目行恒 5 字段不变量）。写入走 AddEntry：
	// 编号若在 NextLessonRef 之后被他人抢占，报冲突而非覆盖。
	body := strings.Join([]string{ref, date, escapePipes(summary), escapePipes(rootCause), escapePipes(fix)}, " | ")
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindLesson, Shard: shard, Ref: ref, Title: summary,
		DateRaw: date, DateNorm: dateNorm, HitCount: 1,
		Tags: *tags, Basic: *basic, Body: body,
	}); err != nil {
		return err
	}
	fmt.Printf("已入库 lessons %s#%s（add）：%s\n", shard, ref, body)
	return nil
}

// addPending 是 add --pending 分支：走 analyze.SubmitLesson 共用通道入
// 待审队列（与 MCP lessons_submit 工具同源零漂移），普通标签不入库——
// /kb 终审走既有 promote 通道；--tags 含 wontfix 时共享层直入库（已知
// 问题自助闭环）。查重命中视为拒（非零退出，不产生候选）。
func addPending(data, shard, date, summary, rootCause, fix, tags string) error {
	s, err := mustOpen(data)
	if err != nil {
		return err
	}
	defer s.Close()
	res, err := analyze.SubmitLesson(s, analyze.LessonSubmitInput{
		Shard: shard, Date: date, Summary: summary, RootCause: rootCause,
		Fix: fix, Tags: store.SplitTags(tags), Source: "cli",
	}, time.Now())
	if err != nil {
		return err
	}
	if res.Duplicate != "" {
		return fmt.Errorf("%s", res.Message)
	}
	if res.Promoted {
		fmt.Printf("已直接入库 lessons %s（wontfix 已知问题，失败时自动注入处置）：%s\n", res.EntryRef, summary)
		return nil
	}
	fmt.Printf("已入待审队列 candidate #%d（/kb 终审后入库）：%s\n", res.CandidateID, summary)
	return nil
}

// cmdRemove/removeRun：zb remove 命令实现。stdin/stdout 注入式签名与
// guardRun 同款——测试沙箱用 strings.Reader 模拟交互确认，零真实环境。
// 确认纪律（用户硬性要求）：--yes 以外无任何绕过路径；--yes 也必须先打印
// 全量清单再执行（确认对象必须是完整事实，批量只确认一次）。
func removeRun(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("remove", flag.ExitOnError)
	kind := fs.String("kind", "", "条目类型 lesson|knowledge|env（必填）")
	idFlag := fs.Int64("id", 0, "单条数字 id（legacy：entry.id，zb query 输出行 id=N；rebuild 会重排 id，建议改用 --handle）")
	handleFlag := fs.String("handle", "", "单条短句柄（entry_id 最短唯一后缀，zb query 输出 handle=，如 ce1e 或 #ce1e；与 --id/--ids 互斥，推荐）")
	idsFlag := fs.String("ids", "", "批量逗号分隔数字 id，如 1,2,3")
	data := dataFlag(fs)
	yes := fs.Bool("yes", false, "跳过交互确认（仅脚本用；changelog 保留全量快照可恢复）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *kind != store.KindLesson && *kind != store.KindKnowledge && *kind != store.KindEnv {
		return fmt.Errorf("--kind 必填且须为 lesson|knowledge|env（得 %q）", *kind)
	}
	// 寻址三选一：--handle（推荐，entry_id 稳定后缀）与 legacy 数字口径
	// （--id 单条 / --ids 批量）互斥；同给拒绝，避免静默偏向一方。
	given := 0
	if *idFlag != 0 {
		given++
	}
	if *idsFlag != "" {
		given++
	}
	if *handleFlag != "" {
		given++
	}
	if given != 1 {
		return fmt.Errorf("--handle / --id / --ids 必须且只能给一个（推荐 --handle <后缀>；--id N 单条；--ids 1,2,3 批量）")
	}
	if *idFlag < 0 {
		return fmt.Errorf("--id 须为正整数（得 %d）", *idFlag)
	}
	ids := []int64{*idFlag}
	if *idsFlag != "" {
		ids = ids[:0]
		seen := make(map[int64]bool)
		for _, part := range strings.Split(*idsFlag, ",") {
			part = strings.TrimSpace(part)
			n, err := strconv.ParseInt(part, 10, 64)
			if part == "" || err != nil || n <= 0 {
				return fmt.Errorf("--ids 段 %q 非正整数", part)
			}
			if seen[n] {
				return fmt.Errorf("--ids 含重复 id %d", n)
			}
			seen[n] = true
			ids = append(ids, n)
		}
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	// --handle 需查表解析，故在开库后落成数字 id（legacy 后续流程复用同一快照/确认路径）。
	if *handleFlag != "" {
		he, err := s.ResolveHandle(*handleFlag)
		if err != nil {
			return err
		}
		ids = []int64{he.ID}
	}
	// 预读全量快照：任一 id 不存在或 kind 不符即整体拒绝（零删除）——
	// 批量不允许「删一半才发现坏 id」。
	items := make([]store.Entry, 0, len(ids))
	for _, id := range ids {
		e, err := s.GetEntryByID(id)
		if err != nil {
			return fmt.Errorf("--id %d: %w", id, err)
		}
		if e.Kind != *kind {
			return fmt.Errorf("id=%d 是 %s 条目（%s#%s），与 --kind %s 不符", id, e.Kind, e.Shard, e.Ref, *kind)
		}
		items = append(items, e)
	}
	for _, e := range items {
		fmt.Fprintf(stdout, "  id=%-4d %s %s#%s %s %s\n",
			e.ID, e.Kind, e.Shard, e.Ref, e.DateNorm, truncateRunesCLI(e.Title, 60))
	}
	fmt.Fprintf(stdout, "共 %d 条。此操作将删除以上条目（changelog 保留全量快照可手工恢复）\n", len(items))
	if !*yes {
		if !confirmRemove(stdin, stdout) {
			return fmt.Errorf("已取消：未删除任何条目")
		}
	}
	for _, e := range items {
		if _, err := s.RemoveEntry(e.ID); err != nil {
			return fmt.Errorf("删除 id=%d: %w", e.ID, err)
		}
		fmt.Fprintf(stdout, "已删除 id=%d %s %s#%s：%s\n",
			e.ID, e.Kind, e.Shard, e.Ref, truncateRunesCLI(e.Title, 60))
	}
	return nil
}

// confirmRemove 读 stdin 一行做 y/N 确认。EOF/读取失败默认拒绝（fail-safe：
// 非交互环境/管道断裂不会误删）；仅显式 y/yes（大小写不敏感）放行。
func confirmRemove(stdin io.Reader, stdout io.Writer) bool {
	fmt.Fprint(stdout, "确认删除？[y/N] ")
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

// cmdEdit 条目字段更新通道（合并操作的正文追加等维护场景）：GetEntryByID
// 读现值→未给的 flag 保持原值→PutEntry 同款写路径（已存在 (kind,ref) 且
// 有差异=update 事件；全同=noop 零写入）。绝不绕过写路径直写库。
func cmdEdit(args []string) error {
	fs := flag.NewFlagSet("edit", flag.ExitOnError)
	kind := fs.String("kind", "", "条目类型 lesson|knowledge（必填）")
	idFlag := fs.Int64("id", 0, "数字 id（legacy：entry.id，zb query 输出行 id=N；rebuild 会重排 id，建议改用 --handle）")
	handleFlag := fs.String("handle", "", "短句柄（entry_id 最短唯一后缀，zb query 输出 handle=，如 ce1e 或 #ce1e；与 --id 互斥，推荐）")
	title := fs.String("title", "", "新标题（缺省保持原值）")
	summary := fs.String("summary", "", "新摘要（缺省保持原值）")
	bodyFile := fs.String("body-file", "", "新正文 markdown 文件（缺省保持原值）")
	tags := fs.String("tags", "", "新 tags（逗号分隔受控 slug，zb tags 查词表；三态：非空=校验后更新，缺省或空串=保持原值；清空须走 --tags-clear）")
	tagsClear := fs.Bool("tags-clear", false, "清除 tags 为空串（=通用恒注入）；与 --tags 互斥")
	shard := fs.String("shard", "", "迁移到新分片（缺省保持原值；lesson 须为合法分片（传错时报错列全），knowledge 非空白即可）")
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *kind != store.KindLesson && *kind != store.KindKnowledge {
		return fmt.Errorf("--kind 必填且须为 lesson|knowledge（得 %q）", *kind)
	}
	if *idFlag < 0 {
		return fmt.Errorf("--id 须为正整数（得 %d）", *idFlag)
	}
	// 寻址二选一：--handle 是稳定身份（entry_id 后缀，rebuild 不变）；
	// --id 是 legacy 数字投影（rebuild 重排）。同给拒绝，避免静默偏向一方。
	if *idFlag > 0 && *handleFlag != "" {
		return fmt.Errorf("--id 与 --handle 互斥（推荐 --handle <后缀>；--id N 为 legacy 数字 id）")
	}
	if *idFlag == 0 && *handleFlag == "" {
		return fmt.Errorf("--id 或 --handle 必须给其一（推荐 --handle <后缀>；--id N 为 legacy）")
	}
	// --tags 显式出现即与 --tags-clear 互斥（含 --tags ""：空串语义=保持原值，
	// 与清除语义冲突，禁让组合静默偏向一方——Go flag 无三态，用 Visit 识别显式传参）。
	tagsGiven := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tags" {
			tagsGiven = true
		}
	})
	if tagsGiven && *tagsClear {
		return fmt.Errorf("--tags 与 --tags-clear 互斥（更新传 --tags <逗号分隔受控slug>；清空回通用只传 --tags-clear）")
	}
	if *title == "" && *summary == "" && *bodyFile == "" && *tags == "" && !*tagsClear && *shard == "" {
		return fmt.Errorf("至少给 --title/--summary/--body-file/--tags/--tags-clear/--shard 之一（全部缺省=无改动，拒绝空跑）")
	}
	// shard 校验（须在 kind 校验之后）：lesson 受白名单约束（与 add/bump 同
	// 边界，错误信息列合法值）；knowledge 自由主题非空白即可（空串=缺省保持
	// 原值，上方至少一个 flag 校验已兜底；TrimSpace 与 ValidateKnowledgeInput
	// 同口径，防纯空白分片名入库）。
	if *shard != "" {
		if *kind == store.KindLesson && !store.LessonShards[*shard] {
			names := make([]string, 0, len(store.LessonShards))
			for n := range store.LessonShards {
				names = append(names, n)
			}
			sort.Strings(names)
			return fmt.Errorf("--shard %q 不在 lesson 分片白名单内（合法值: %s）", *shard, strings.Join(names, "/"))
		}
		if *kind == store.KindKnowledge && strings.TrimSpace(*shard) == "" {
			return fmt.Errorf("--shard 须为非空白的分片名（得 %q）", *shard)
		}
	}
	if err := rejectNewlines(*title, *summary, *tags, *shard); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	// 受控校验 fail-closed：未知 slug 拒绝执行（须在库开后查 tag 表，与 add 同口径）。
	if err := s.ValidateTags(*tags); err != nil {
		return err
	}
	// --handle → 按 entry_id 解析（ref 重复也不歧义），再落到数字 id 走既有
	// 编辑逻辑；--id 维持 legacy 直取。二者已在入口互斥。
	targetID := *idFlag
	if *handleFlag != "" {
		he, err := s.ResolveHandle(*handleFlag)
		if err != nil {
			return err
		}
		targetID = he.ID
	}
	e, err := s.GetEntryByID(targetID)
	if err != nil {
		return err
	}
	if e.Kind != *kind {
		return fmt.Errorf("id=%d 是 %s 条目（%s#%s），与 --kind %s 不符", targetID, e.Kind, e.Shard, e.Ref, *kind)
	}
	// --shard 显式给出即迁移分片（含与现值相同的显式传参：PutEntry 全同判定
	// 自然归入 noop，零写入）。
	if *shard != "" {
		e.Shard = *shard
	}
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil {
		return fmt.Errorf("读正文: %w", err)
	}
	if !ok {
		// fail-closed：content 缺行时无从保持原值，禁止把正文静默改空。
		return fmt.Errorf("id=%d 正文缺失（content 库无行），拒绝编辑以防清空", targetID)
	}
	if *bodyFile != "" {
		b, err := os.ReadFile(*bodyFile)
		if err != nil {
			return fmt.Errorf("读 --body-file: %w", err)
		}
		if len(b) == 0 {
			return fmt.Errorf("--body-file %s 为空文件（清空正文请走人工 rebuild 流程）", *bodyFile)
		}
		body = string(b)
	}
	if *title != "" {
		e.Title = *title
	}
	if *summary != "" {
		e.Summary = *summary
	}
	// tags 三态：--tags 非空=新值；--tags-clear=空串（回通用恒注入）；否则保持原值。
	// noop 判定由 PutEntry 的 existTags==p.Tags 承担（清空已空 tags=零写入）。
	newTags := e.Tags
	if *tagsClear {
		newTags = ""
	} else if *tags != "" {
		newTags = *tags
	}
	op, _, err := s.PutEntry(store.Payload{
		// 显式身份：edit 已按数字 id 精确定位条目，若不带 EntryID，
		// PutEntry 会回落到 (kind,ref) 定位，ref 撞号（lesson ref 可重复）时报定位歧义。
		EntryID: e.EntryID,
		Kind:    e.Kind, Shard: e.Shard, Ref: e.Ref, Title: e.Title,
		Summary: e.Summary, Aliases: e.Aliases, DateRaw: e.DateRaw,
		DateNorm: e.DateNorm, HitCount: e.HitCount, LastHit: e.LastHit,
		Tags: newTags, Basic: e.Basic, Body: body,
	})
	if err != nil {
		return err
	}
	if op == "noop" {
		fmt.Printf("无改动：id=%d 字段与库中一致（零写入零日志）\n", targetID)
		return nil
	}
	fmt.Printf("已更新 id=%d %s %s#%s（op=%s，changelog 留 update 事件）：%s\n",
		targetID, e.Kind, e.Shard, e.Ref, op, truncateRunesCLI(e.Title, 60))
	return nil
}

// cmdTags 列出受控标签词表（slug/中文名/类别）。
func cmdTags(args []string) error {
	fs := flag.NewFlagSet("tags", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	tags, err := s.ListTags()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "slug\t名称\t类别")
	for _, t := range tags {
		fmt.Fprintf(w, "%s\t%s\t%s\n", t.Slug, t.Name, t.Kind)
	}
	fmt.Fprintln(w, "\n空 tags=通用（恒注入）；标签集 = 项目标签 ∪ 平台标签（windows/macos 按运行时自动叠加）")
	return w.Flush()
}

// escapePipes 字段内竖线转义为 \|（与 httpapi promote 同形态，
// 保证条目行 " | " 分割恒得 5 字段）。
func escapePipes(f string) string { return strings.ReplaceAll(f, "|", `\|`) }

// rejectNewlines 拒绝含换行的字段（「条目=单行」不变量：changelog 与 lessons
// md 条目都按行解析，字段内 \n/\r 会撕裂条目；与 HTTP promote 同口径同文案）。
func rejectNewlines(fields ...string) error {
	for _, f := range fields {
		if strings.ContainsAny(f, "\n\r") {
			return fmt.Errorf("字段禁换行，多段内容用分号/①②连接: %q", f)
		}
	}
	return nil
}

// cmdBump lesson 命中计数 +1，两种寻址形态：
//   - zb bump <handle>        新主形态：handle=entry_id 最短唯一后缀（zb query
//     输出 handle=），ref 重复也能精确定位；
//   - zb bump <shard> <ref>   兼容旧形态；同 (shard,ref) 多条时 store 侧
//     fail-closed（错误列候选 handle），绝不静默取首行。
func cmdBump(args []string) error {
	fs := flag.NewFlagSet("bump", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 && len(rest) != 2 {
		return fmt.Errorf("bump 需要 1 个位置参数 <handle>（推荐）或 2 个 <shard> <ref>（兼容；重复编号会失败）；得 %d 个", len(rest))
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	if len(rest) == 1 {
		e, err := s.ResolveHandle(rest[0])
		if err != nil {
			return err
		}
		if e.Kind != store.KindLesson {
			return fmt.Errorf("handle %q 指向 %s 条目（%s#%s），bump 只支持 lesson", rest[0], e.Kind, e.Shard, e.Ref)
		}
		if err := s.BumpEntryID(e.EntryID, time.Now()); err != nil {
			return err
		}
		fmt.Printf("lessons %s#%s（entry_id=%s）hit_count → %d\n", e.Shard, e.Ref, e.EntryID, e.HitCount+1)
		return nil
	}
	newHit, err := s.BumpLesson(rest[0], rest[1], time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("lessons %s#%s hit_count → %d\n", rest[0], rest[1], newHit)
	return nil
}

// ---- candidate 子命令（写通道唯一不变量：headless agent 与人工均经此
// 入库/拒绝，store.PromoteCandidate/RejectCandidate 与 HTTP promote 同源）----

// candidateStatuses 是 list --status 的合法取值（空串=全量）。
var candidateStatuses = map[string]bool{
	"":                        true,
	store.CandStatusCandidate: true,
	store.CandStatusPromoted:  true,
	store.CandStatusRejected:  true,
	store.CandStatusDismissed: true,
}

func cmdCandidate(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("candidate 需要子命令: list / promote / reject")
	}
	switch args[0] {
	case "list":
		return cmdCandidateList(args[1:])
	case "promote":
		return cmdCandidatePromote(args[1:])
	case "reject":
		return cmdCandidateReject(args[1:])
	default:
		return fmt.Errorf("未知 candidate 子命令: %s（可用: list/promote/reject）", args[0])
	}
}

func cmdCandidateList(args []string) error {
	fs := flag.NewFlagSet("candidate list", flag.ExitOnError)
	data := dataFlag(fs)
	status := fs.String("status", store.CandStatusCandidate,
		"状态过滤（candidate/promoted/rejected/dismissed，空串=全量）")
	limit := fs.Int("limit", 0, "最多列出 N 条（0=不限）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !candidateStatuses[*status] {
		return fmt.Errorf("--status %q 须为 candidate/promoted/rejected/dismissed 或空串", *status)
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	cands, err := s.ListCandidates(*status)
	if err != nil {
		return err
	}
	if *limit > 0 && len(cands) > *limit {
		cands = cands[:*limit]
	}
	out, err := candidateListText(cands)
	if err != nil {
		return err
	}
	fmt.Print(out)
	return nil
}

// truncRunes 超长字段截断加省略号（表格列宽保护；rune 计数防截半个汉字）。
func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// candidateListText 渲染候选表格（tabwriter 对齐；draft 损坏行降级占位
// 不阻断列表——fail-open）。KIND 列区分
// lesson（错误聚类）与 knowledge（知识人工提交）候选；knowledge 候选的
// 摘要列降级用 draft.Title（聚类 Representative 为空）。
func candidateListText(cands []store.Candidate) (string, error) {
	var buf strings.Builder
	w := tabwriter.NewWriter(&buf, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "ID\tKIND\tSTATUS\tCOUNT\tLAST_SEEN\tSUMMARY\tNOTE"); err != nil {
		return "", err
	}
	for _, c := range cands {
		var d store.CandidateDraft
		count, lastSeen, summary := "-", "-", "(draft 非法)"
		if err := json.Unmarshal([]byte(c.Draft), &d); err == nil {
			count = strconv.Itoa(d.Count)
			lastSeen = d.LastSeen
			summary = d.Representative
			if c.Kind == store.KindKnowledge && summary == "" {
				summary = d.Title
			}
		}
		if _, err := fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			c.ID, c.Kind, c.Status, count, lastSeen, truncRunes(summary, 60), truncRunes(c.Note, 60)); err != nil {
			return "", err
		}
	}
	if err := w.Flush(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func cmdCandidatePromote(args []string) error {
	fs := flag.NewFlagSet("candidate promote", flag.ExitOnError)
	data := dataFlag(fs)
	shard := fs.String("shard", "", "目标分片（general/cpp/windows/toolchain/zcode/experiment）")
	summary := fs.String("summary", "", "一句话摘要（必填）")
	rootCause := fs.String("root-cause", "", "根因（必填）")
	fix := fs.String("fix", "", "正确模式（必填）")
	date := fs.String("date", "", "日期（MM-DD 或 YYYY-MM-DD，缺省今天）")
	note := fs.String("note", "", "决策留痕（证据摘要：会话 ID+错误码）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return fmt.Errorf("promote 需要 1 个位置参数: <id>（得到 %d 个）", len(rest))
	}
	id, err := strconv.ParseInt(rest[0], 10, 64)
	if err != nil || id < 1 {
		return fmt.Errorf("id 须为正整数: %q", rest[0])
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	res, err := s.PromoteCandidate(store.PromoteInput{
		ID: id, Shard: *shard, Summary: *summary, RootCause: *rootCause,
		Fix: *fix, Date: *date, Note: *note, Now: time.Now(),
	})
	if err != nil {
		return err
	}
	fmt.Printf("已入库 lessons %s#%s（candidate %d promote）：%s\n", res.Shard, res.Ref, id, res.Title)
	if note := strings.TrimSpace(*note); note != "" {
		fmt.Printf("留痕：%s\n", note)
	}
	return nil
}

func cmdCandidateReject(args []string) error {
	fs := flag.NewFlagSet("candidate reject", flag.ExitOnError)
	data := dataFlag(fs)
	reason := fs.String("reason", "", "拒绝理由（必填，留痕供回溯）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return fmt.Errorf("reject 需要 1 个位置参数: <id>（得到 %d 个）", len(rest))
	}
	id, err := strconv.ParseInt(rest[0], 10, 64)
	if err != nil || id < 1 {
		return fmt.Errorf("id 须为正整数: %q", rest[0])
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.RejectCandidate(id, *reason); err != nil {
		return err
	}
	fmt.Printf("已拒绝 candidate %d（reason：%s）\n", id, strings.TrimSpace(*reason))
	return nil
}

// ---- knowledge 子命令（补齐 knowledge 单条写入口：此前仅 import-knowledge
// 批量导与 sync 重放，无人工/headless 单条新增通道）----

func cmdKnowledge(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("knowledge 需要子命令: add / approve")
	}
	switch args[0] {
	case "add":
		return cmdKnowledgeAdd(args[1:])
	case "approve":
		return cmdKnowledgeApprove(args[1:])
	default:
		return fmt.Errorf("未知 knowledge 子命令: %s（可用: add/approve）", args[0])
	}
}

// cmdKnowledgeAdd 新增 knowledge 条目。字段对齐 store.Payload 的 knowledge
// 形态（importer.ImportKnowledge 同构）：shard=域、ref=条目键（UNIQUE，
// 冲突报错不覆盖）、title/summary/aliases 供 FTS，body=markdown 全文
// （--body 单行内联或 --body-file 文件，二选一）。
// 知识入库通道改造（2026-09-19）：统一过共用校验器 ValidateKnowledgeInput
// （详细度门槛：aliases 必填、body ≥200 字符且含示例结构——auto/直入均不
// 豁免）；--pending 提交为待审候选（draft 存完整材料，采纳时自动取号
// kb-<n>——pending 模式位置参数 ref 可省略：<shard> <title> 两段即合法，
// 给了三段也忽略 ref），缺省仍直入（ref 用位置参数，既有脚本兼容）。
func cmdKnowledgeAdd(args []string) error {
	fs := flag.NewFlagSet("knowledge add", flag.ExitOnError)
	data := dataFlag(fs)
	summary := fs.String("summary", "", "一句话简介（缺省=title）")
	aliases := fs.String("aliases", "", "检索别名（逗号分隔，必填）")
	body := fs.String("body", "", "正文 markdown（与 --body-file 二选一）")
	bodyFile := fs.String("body-file", "", "正文 markdown 文件路径（与 --body 二选一）")
	pending := fs.Bool("pending", false, "提交为待审候选（缺省直接入库；采纳时自动编号 kb-<n>，位置参数 ref 可省略——两段 <shard> <title> 即合法）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	var shard, ref, title string
	if *pending {
		// ref 由采纳时自动取号：两段（省略 ref）或三段（ref 忽略）均可。
		if len(rest) != 2 && len(rest) != 3 {
			return fmt.Errorf("--pending 需要 2 或 3 个位置参数: <shard> [<ref>] <title>（得到 %d 个）", len(rest))
		}
		if len(rest) == 2 {
			shard, title = rest[0], rest[1]
		} else {
			shard, ref, title = rest[0], rest[1], rest[2]
		}
		if shard == "" || title == "" {
			return fmt.Errorf("shard/title 必填非空")
		}
	} else {
		if len(rest) != 3 {
			return fmt.Errorf("add 需要 3 个位置参数: <shard> <ref> <title>（得到 %d 个）", len(rest))
		}
		shard, ref, title = rest[0], rest[1], rest[2]
		if shard == "" || ref == "" || title == "" {
			return fmt.Errorf("shard/ref/title 必填非空")
		}
	}
	if err := rejectNewlines(shard, ref, title, *summary, *aliases); err != nil {
		return err
	}
	if (*body == "") == (*bodyFile == "") {
		return fmt.Errorf("--body 与 --body-file 必须二选一")
	}
	content := *body
	if *bodyFile != "" {
		b, err := os.ReadFile(*bodyFile)
		if err != nil {
			return fmt.Errorf("读 --body-file: %w", err)
		}
		content = string(b)
	}
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("正文不能为空")
	}
	sum := *summary
	if sum == "" {
		sum = title
	}
	// 共用校验器与 HTTP submit 同源（fail-closed）：缺项聚合中文报错。
	if err := store.ValidateKnowledgeInput(store.KnowledgeInput{
		Title: title, Shard: shard, Aliases: *aliases, Summary: sum, Body: content,
	}); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	if *pending {
		id, err := s.InsertKnowledgeCandidate(store.KnowledgeInput{
			Title: title, Shard: shard, Aliases: *aliases, Summary: sum, Body: content,
		}, time.Now().Format(time.RFC3339))
		if err != nil {
			return err
		}
		fmt.Printf("已提交待审 candidate %d（knowledge）：%s\n", id, title)
		return nil
	}
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindKnowledge, Shard: shard, Ref: ref, Title: title,
		Summary: sum, Aliases: *aliases, Body: content,
	}); err != nil {
		return err
	}
	fmt.Printf("已入库 knowledge %s/%s：%s\n", shard, ref, title)
	return nil
}

// cmdKnowledgeApprove 把 knowledge 候选人审采纳入库（与 HTTP
// /api/knowledge/approve 同源 store.ApproveKnowledgeCandidate；拒绝走既有
// `zb candidate reject <id>`）。五个 --xxx 覆盖 flag 缺省回落候选 draft
// 原值，覆盖值与回落值统一过共用校验器。
func cmdKnowledgeApprove(args []string) error {
	fs := flag.NewFlagSet("knowledge approve", flag.ExitOnError)
	data := dataFlag(fs)
	title := fs.String("title", "", "覆盖标题（缺省=候选原值）")
	shard := fs.String("shard", "", "覆盖知识域（缺省=候选原值）")
	aliases := fs.String("aliases", "", "覆盖检索别名（缺省=候选原值）")
	summary := fs.String("summary", "", "覆盖一句话摘要（缺省=候选原值）")
	body := fs.String("body", "", "覆盖正文 markdown（与 --body-file 二选一，缺省=候选原值）")
	bodyFile := fs.String("body-file", "", "覆盖正文 markdown 文件路径（与 --body 二选一）")
	note := fs.String("note", "", "决策留痕（缺省=自动文案）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return fmt.Errorf("approve 需要 1 个位置参数: <id>（得到 %d 个）", len(rest))
	}
	id, err := strconv.ParseInt(rest[0], 10, 64)
	if err != nil || id < 1 {
		return fmt.Errorf("id 须为正整数: %q", rest[0])
	}
	// 两个都给才冲突；都空=回落候选原值（approve 特有，与 add 的必填二选一不同）。
	if *body != "" && *bodyFile != "" {
		return fmt.Errorf("--body 与 --body-file 必须二选一")
	}
	content := *body
	if *bodyFile != "" {
		b, err := os.ReadFile(*bodyFile)
		if err != nil {
			return fmt.Errorf("读 --body-file: %w", err)
		}
		content = string(b)
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	res, err := s.ApproveKnowledgeCandidate(store.KnowledgeApproveInput{
		ID: id, Title: *title, Shard: *shard, Aliases: *aliases,
		Summary: *summary, Body: content, Note: *note, Now: time.Now(),
	})
	if err != nil {
		return err
	}
	fmt.Printf("已入库 knowledge %s/%s（candidate %d 采纳）：%s\n", res.Shard, res.Ref, id, res.Title)
	return nil
}

// cmdCutover 切换旧 md 机制到 zb 服务化（危险操作：缺 --yes 仅 dry-run；
// --rollback 回滚最近一次，hook/MCP 注册不动）。真切换由用户/主代理终验执行。
func cmdCutover(args []string) error {
	fs := flag.NewFlagSet("cutover", flag.ExitOnError)
	home := homeFlag(fs)
	data := dataFlag(fs)
	yes := fs.Bool("yes", false, "确认执行（缺省 dry-run 只打印计划，零改动）")
	rollback := fs.Bool("rollback", false, "回滚最近一次 cutover（AGENTS.md 快照还原+目录归位）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		return err
	}
	if *rollback {
		rep, err := cliops.Rollback(homeAbs)
		if err != nil {
			return err
		}
		for _, line := range rep.Lines() {
			fmt.Println(line)
		}
		return nil
	}
	exeAbs, err := absExe()
	if err != nil {
		return err
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	rep, err := cliops.Cutover(cliops.CutoverOptions{
		Home: homeAbs, DataDir: dataAbs, ExePath: exeAbs, Yes: *yes, Now: time.Now(),
	})
	if err != nil {
		return err
	}
	for _, line := range rep.Lines() {
		fmt.Println(line)
	}
	return nil
}

// findGitRoot 从 start 逐级向上找 .git（目录或 worktree 的 .git 文件），
// 返回 repo 根。找不到返回错误（调用方提示 --repo 显式指定）。
func findGitRoot(start string) (string, error) {
	cur, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("从 %s 向上未找到 .git——用 --repo 显式指定 zb repo 路径", start)
		}
		cur = parent
	}
}

// repoFlagResolver 解析 --repo 缺省（可注入：测试传假 exe 目录，避免依赖
// 真实 go test 临时目录找 .git）。
func resolveRepo(flagVal, exeDir string) (string, error) {
	if flagVal != "" {
		return filepath.Abs(flagVal)
	}
	return findGitRoot(exeDir)
}

// cmdSyncPush 数据根 changelog → repo/data/ 中转副本（git 提交由用户执行）。
func cmdSyncPush(args []string) error {
	fs := flag.NewFlagSet("sync-push", flag.ExitOnError)
	data := dataFlag(fs)
	repo := fs.String("repo", "", "zb repo 路径（缺省=exe 所在目录向上的 git 根）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	repoAbs, err := resolveRepo(*repo, filepath.Dir(exe))
	if err != nil {
		return err
	}
	dst, err := cliops.SyncPush(filepath.Join(*data, "changelog.jsonl"), repoAbs)
	if err != nil {
		return err
	}
	fmt.Printf("sync-push 完成: %s → %s\n", filepath.Join(*data, "changelog.jsonl"), dst)
	fmt.Println("随后: git add data/changelog.jsonl && git commit -m \"zkb: 同步变更日志\" && git push")
	return nil
}

// cmdSyncPull repo/data/ 副本 → 数据根 + 自动 sync-apply（本地含未推送
// 事件时 fail-closed 拒绝覆盖）。
func cmdSyncPull(args []string) error {
	fs := flag.NewFlagSet("sync-pull", flag.ExitOnError)
	data := dataFlag(fs)
	repo := fs.String("repo", "", "zb repo 路径（缺省=exe 所在目录向上的 git 根）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	repoAbs, err := resolveRepo(*repo, filepath.Dir(exe))
	if err != nil {
		return err
	}
	dataAbs, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	rep, err := cliops.SyncPull(dataAbs, repoAbs)
	if err != nil {
		return err
	}
	for _, c := range rep.Conflicts {
		fmt.Fprintf(os.Stderr, "冲突 %s: 库=%s changelog=%s（%s）——建议人工裁决后再同步\n",
			c.EntryID, c.DBHash, c.LogHash, c.Reason)
	}
	if len(rep.Conflicts) > 0 {
		return fmt.Errorf("sync-pull: 检测到 %d 条冲突，未写入任何数据", len(rep.Conflicts))
	}
	fmt.Printf("sync-pull 完成: 应用 %d 条 / 跳过 %d 条（已最新）/ 冲突 0 条\n",
		rep.Applied, rep.Skipped)
	return nil
}

// cmdMigrateData 数据根迁移（旧 exe 同级 data/ → 新默认数据根）。
func cmdMigrateData(args []string) error {
	fs := flag.NewFlagSet("migrate-data", flag.ExitOnError)
	from := fs.String("from", "", "旧数据目录（含 zkb-index.db/zkb-content.db/changelog.jsonl；必填）")
	to := fs.String("to", "", "新数据目录（缺省=新默认数据根 <数据根>/db）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" {
		return fmt.Errorf("--from 必填（旧数据目录，如 exe 同级 data/）")
	}
	toDir := *to
	if toDir == "" {
		toDir = paths.DBDir()
	}
	rep, err := cliops.MigrateData(*from, toDir)
	if err != nil {
		return err
	}
	for _, line := range rep.Lines() {
		fmt.Println(line)
	}
	return nil
}

// splitFlagValueArgs 把 args 拆为 flag 段与位置段：Go flag 包遇首个位置
// 参数即停（`zb export-session <ref> -o x.md` 的 -o 会被吞成位置参数，flag
// 静默失效），故按值参集合预拆——valueFlags 中的 flag 后随一个值，bool
// flag 不后随；`--` 及其后全归位置段（与 fs.Parse 语义一致）。位置段由
// 调用方显式取 ref（不可走 fs.Args()，flag 段里已无位置参数）。
func splitFlagValueArgs(args []string, valueFlags map[string]bool) (flagArgs, posArgs []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			return
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			posArgs = append(posArgs, a)
			continue
		}
		flagArgs = append(flagArgs, a)
		// 含 = 的 -o=x 形态 name 不在 valueFlags，自然不吞下一个。
		if valueFlags[strings.TrimLeft(a, "-")] && i+1 < len(args) {
			flagArgs = append(flagArgs, args[i+1])
			i++
		}
	}
	return
}

// cmdExportSession 整会话导出 Markdown（可选 PDF）：ref 为 session_id
// 前缀（session_ 前缀或裸 hex）或标题子串；多命中列清单报错裁决。
// ZCode 会话库只读（analyze.RoDSN），渲染与 PDF 壳在 internal/sessionexport。
func cmdExportSession(args []string) error {
	fs := flag.NewFlagSet("export-session", flag.ExitOnError)
	out := fs.String("o", "", "输出 Markdown 路径（缺省 ./session-<id 末 8 位>.md）")
	pdf := fs.Bool("pdf", false, "同时产出 PDF（md 仍写出；需本机 Edge/Chrome，--browser 可指定）")
	list := fs.Bool("list", false, "列出最近 20 个会话后退出（不需 ref）")
	zcodeDB := fs.String("zcode-db", "", "ZCode db.sqlite 路径（缺省 ~/.zcode/cli/db/db.sqlite，mode=ro 只读）")
	browser := fs.String("browser", "", "PDF 渲染浏览器路径（缺省自动探测 Edge/Chrome）")
	toolLimit := fs.Int("tool-output-limit", 2000, "工具输出截断长度（字符，0=不限）")
	noReasoning := fs.Bool("no-reasoning", false, "不导出思考过程（reasoning）块")
	rounds := fs.Int("rounds", 0, "只导最近 N 个用户轮（0=全部）")
	flagArgs, posArgs := splitFlagValueArgs(args, map[string]bool{
		"o": true, "zcode-db": true, "browser": true, "tool-output-limit": true,
		"rounds": true,
	})
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	dbPath := *zcodeDB
	if dbPath == "" {
		var err error
		if dbPath, err = defaultZCodeDB(); err != nil {
			return err
		}
	}
	if *list {
		sessions, err := sessionexport.FindSessions(dbPath, "", 20)
		if err != nil {
			return err
		}
		if len(sessions) == 0 {
			fmt.Println("无会话。")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\t更新时间\t标题")
		for _, s := range sessions {
			fmt.Fprintf(w, "%s\t%s\t%s\n", s.ID, s.UpdatedAt.Format("2006-01-02 15:04"), s.Title)
		}
		return w.Flush()
	}
	ref := ""
	if len(posArgs) > 0 {
		ref = strings.TrimSpace(posArgs[0])
	}
	if ref == "" {
		return fmt.Errorf("用法: zb export-session <id 前缀|标题关键词>（--list 查看最近会话）")
	}
	sessions, err := sessionexport.FindSessions(dbPath, ref, 20)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		return fmt.Errorf("未找到匹配会话: %s（--list 查看最近会话）", ref)
	}
	if len(sessions) > 1 {
		fmt.Printf("命中 %d 条会话，请加长关键词或使用完整 id：\n", len(sessions))
		for _, s := range sessions {
			fmt.Printf("  %s  %s  %s\n", s.ID, s.UpdatedAt.Format("2006-01-02 15:04"), s.Title)
		}
		return fmt.Errorf("ref %q 命中 %d 条会话，未唯一", ref, len(sessions))
	}
	sid := sessions[0].ID
	doc, err := sessionexport.LoadSessionWithLimit(dbPath, sid, *toolLimit)
	if err != nil {
		return err
	}
	sessionexport.KeepLastRounds(doc, *rounds)
	outPath := *out
	if outPath == "" {
		// id 末 8 位（去 session_ 前缀）与 httpapi exportDisposition 的
		// ASCII 回退段同源；长度不足取全长。
		id8 := strings.TrimPrefix(sid, "session_")
		if len(id8) > 8 {
			id8 = id8[len(id8)-8:]
		}
		outPath = "session-" + id8 + ".md"
	}
	opts := sessionexport.Opts{ToolOutputLimit: *toolLimit, IncludeReasoning: !*noReasoning}
	md := sessionexport.RenderMarkdown(doc, opts)
	if err := os.WriteFile(outPath, []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Printf("导出完成: %s（%d 字符，%d 轮）\n", outPath, utf8.RuneCountInString(md), len(doc.Turns))
	if *pdf {
		pdfPath := strings.TrimSuffix(outPath, filepath.Ext(outPath)) + ".pdf"
		htmlDoc := sessionexport.RenderHTML(doc, sessionexport.Opts{
			ToolOutputLimit: *toolLimit, IncludeReasoning: !*noReasoning, ExpandDetails: true,
		})
		if err := sessionexport.PrintPDF(htmlDoc, pdfPath, *browser); err != nil {
			return err
		}
		fmt.Printf("PDF 完成: %s\n", pdfPath)
	}
	return nil
}
