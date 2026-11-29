// execstats.go：run_script 执行统计与错误归因（2026-11-29 M4）。
//
// 两个目的（计划见 task/2026-11-29-zb内置模板库与执行面归因.md）：
//  1. 失败按 stderr 文本特征归六类（none/timeout/spawn/syntax/import/data/
//     exit），随响应返回 Hint——只做建议，不解析 traceback 结构（跨 Python
//     版本脆弱；领域致命项 4）。
//  2. 每次执行向 <data>/exec-stats.jsonl 追加一行元数据记录（不含代码正文/
//     输出/cwd，防密钥进数据根），zb exec stats 聚合「哪类错最多」。
//
// 不变量：recordExec 任何错误只写 stderr（fail-open，绝不影响工具返回）；
// 追加写用 O_APPEND + 单次整行 Write + 进程内 sync.Mutex（MCP 执行池多
// goroutine，禁每条 Open/Close 竞态；领域致命项 3）。
package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ExecStatsFilename 是数据根下的执行统计文件名（MCP 落盘与 zb exec stats
// 聚合共用同一常量，防两处契约漂移）。
const ExecStatsFilename = "exec-stats.jsonl"

// execRecord 是 exec-stats.jsonl 的单行契约。字段刻意只含元数据：禁落代码
// 正文/stdout/stderr/cwd（防把密钥写进数据根）。
type execRecord struct {
	TS         string `json:"ts"` // RFC3339
	Tool       string `json:"tool"`
	Lang       string `json:"lang"`
	OK         bool   `json:"ok"`
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out"`
	DurationMS int64  `json:"duration_ms"`
	Class      string `json:"class"`
}

// ExecRecord 是 execRecord 的导出别名：cmd/zb/exec_cli.go 解析同一 JSONL
// 契约用，单行字段定义只此一处。
type ExecRecord = execRecord

// execStatsMu 串行化进程内的追加写（同进程多 goroutine 共享一个 serve 数据
// 根）；跨进程行级原子性依赖 O_APPEND 单次写入。
var execStatsMu sync.Mutex

// 分类特征表集中于此：只读 stderr 文本特征、首匹配优先、未知归 exit。
var (
	pySyntaxMarkers = []string{"SyntaxError", "IndentationError"}
	pyImportMarkers = []string{"ModuleNotFoundError", "ImportError"}
	pyDataMarkers   = []string{
		"KeyError", "IndexError", "TypeError", "ValueError", "AttributeError",
		"FileNotFoundError", "UnicodeDecodeError", "UnicodeEncodeError", "JSONDecodeError",
	}
)

// containsAny 报告 s 是否含 marks 中任一项（分类表的唯一匹配原语）。
func containsAny(s string, marks []string) bool {
	for _, m := range marks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// goCompileClass 按 go 编译器诊断文本归 import/syntax；无匹配返回 ""（调用方
// 决定回落到 spawn/exit）。SpawnError 与 stderr 两个来源共用同一规则表。
func goCompileClass(text string) string {
	switch {
	case strings.Contains(text, "cannot find package"),
		strings.Contains(text, "no required module provides package"):
		return "import"
	case strings.Contains(text, "undefined:"),
		strings.Contains(text, "declared and not used"),
		strings.Contains(text, "syntax error"):
		return "syntax"
	}
	return ""
}

// classifyOutcome 按固定顺序首匹配归因：
//
//	Timeout          → timeout
//	SpawnError 非空  → go 编译诊断细分 import/syntax，其余 spawn
//	ExitCode == 0    → none
//	go：stderr 诊断同规则细分，其余 exit
//	python：SyntaxError/IndentationError → syntax；ModuleNotFoundError/ImportError
//	        → import；KeyError 等数据类 → data；其余 exit
//
// 纯函数（无 IO/无状态），规则表改动只在此处一处。
func classifyOutcome(lang string, out execOutcome) string {
	if out.TimedOut {
		return "timeout"
	}
	if out.SpawnError != "" {
		// go 编译失败的诊断由 buildGoCached 以 SpawnError 承载（文本即编译器
		// 输出）：不细分会让编译错长期显示 spawn，掩盖「哪类错重复最多」。
		if lang == "go" {
			if c := goCompileClass(out.SpawnError); c != "" {
				return c
			}
		}
		return "spawn"
	}
	if out.ExitCode == 0 {
		return "none"
	}
	if lang == "go" {
		if c := goCompileClass(out.Stderr); c != "" {
			return c
		}
		return "exit"
	}
	if containsAny(out.Stderr, pySyntaxMarkers) {
		return "syntax"
	}
	if containsAny(out.Stderr, pyImportMarkers) {
		return "import"
	}
	if containsAny(out.Stderr, pyDataMarkers) {
		return "data"
	}
	return "exit"
}

// hintFor 按错误类给一条可执行建议（纯函数；none 返回空串）。建议只补充
// 下一步动作，不改变退出码或重试语义（领域致命项 5）。
func hintFor(class, lang string) string {
	switch class {
	case "import":
		if lang == "go" {
			return "导入失败：外部依赖先 go get（或项目 go.mod 补依赖）后重跑；仅标准库可自包含；未使用的导入直接删除"
		}
		return "导入失败：先用 run_script 探测 importlib.util.find_spec('模块名') 确认可用后再跑；缺失依赖改用 go 单 exe 或 run_exec 调现成工具"
	case "data":
		return "数据形态不符：先打印 type(x)、repr(x)[:500]、list(x.keys()) 再取值，别按猜测的字段名直接索引"
	case "syntax":
		if lang == "go" {
			return "编译错误：按 go 编译器输出的 文件:行:列 修对应代码（undefined:=未定义标识符，declared and not used=声明未使用）后重跑"
		}
		return "语法错误：按 stderr 给出的行号修对应位置后重跑（python 全文件编译后才执行，语法错无副作用）"
	case "timeout":
		return "超时：拆成小批多次执行，或显式调大 timeout_ms（上限 600000）"
	case "spawn":
		if lang == "go" {
			return "进程未启动：按 spawn_error 修参数（code/lang/cwd 绝对路径）或环境（go 工具链在 PATH、编译缓存目录可写）"
		}
		return "进程未启动：按 spawn_error 修参数（code/lang/cwd 绝对路径）或解释器环境（python 是否在 PATH）"
	case "none":
		return ""
	default: // exit
		return "非零退出但非已知错误类：看 stderr 末尾定位；若脚本主动 sys.exit(n) 表达业务结果则忽略本提示"
	}
}

// recordExec 追加一条执行记录到 <data>/exec-stats.jsonl（fail-open）。
// s.store==nil（测试等场景）直接返回；打开/写/关闭失败只写 stderr，绝不
// panic、绝不影响调用方返回值（领域致命项 3）。
func (s *Server) recordExec(rec execRecord) {
	if s.store == nil {
		return
	}
	line, err := json.Marshal(rec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb: exec-stats 序列化失败: %v\n", err)
		return
	}
	path := filepath.Join(s.store.DataDir(), ExecStatsFilename)
	execStatsMu.Lock()
	defer execStatsMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb: exec-stats 打开失败 %s: %v\n", path, err)
		return
	}
	// 单次 Write 整行（含换行）：互斥 + O_APPEND 保证行不交错。
	if _, err := f.Write(append(line, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "zb: exec-stats 写入失败 %s: %v\n", path, err)
	}
	if err := f.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "zb: exec-stats 关闭失败 %s: %v\n", path, err)
	}
}
