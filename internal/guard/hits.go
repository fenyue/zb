// hits.go：围栏命中留痕（B1 观测闭环）。deny 与 ask 出口各记一行；纯文件
// O_APPEND 单行 JSONL
// ——零 SQLite 零网络零 fsync（毫秒级，领域致命项 4），错误一律静默
// （fail-open：留痕失败不得影响判定，领域致命项 B1 契约）。

package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HitsFile 留痕文件名（数据根下）：cmd 写侧与 ops tmpclean 30 天行压缩侧
// 共用单一事实源，禁再写字面量（对齐 RootsFile 先例）。
const HitsFile = "guard-hits.jsonl"

// hitCmdMaxRunes 留痕 cmd 字段截断上限（B1 契约：500 rune）。
const hitCmdMaxRunes = 500

// ProbeEnvVar 探针标记环境变量：自测探针脚本运行时置 ZB_GUARD_PROBE=1，其
// guard 命中带 probe=true——近 30 天 R-write 命中大头是 zb 自测探针（手工跑
// tmp/ 探针二进制等）污染，观测侧（internal/obsreport）统计真实拦截（指标
// ③④）时按该标记排除。
const ProbeEnvVar = "ZB_GUARD_PROBE"

// hitRecord 单行留痕；字段序即 JSON 输出序（契约固定，serve 端按此解析，
// 新增字段一律尾加禁插中间）。Cwd 尾加（2026-09-19 T3 观测）：记录 stdin
// payload 的 cwd 原值——MSYS（/f/...）与 Windows（F:\...）形态混用是相对
// 路径误报溯源的关键观测点，留痕此前无此字段只能推演。
type hitRecord struct {
	Ts      string   `json:"ts"`
	Rule    string   `json:"rule"`
	Action  string   `json:"action"` // "deny" | "ask" | "allow"（allow=allow_paths 白名单放行）
	Paths   []string `json:"paths"`
	Project string   `json:"project"`
	Cmd     string   `json:"cmd"`
	Cwd     string   `json:"cwd"`
	// Session/DirRaw 尾加（S1 drift 观测，2026-09-21）：session=锚定键
	// 原值；dir_raw=即时 --dir TrimSpace 原值（锚定与否都记）——project
	//（锚定基线）≠ dir_raw 即 ${ZCODE_PROJECT_DIR} 漂移证据。omitempty：
	// hint/agent 侧无此概念传空省略，serve 端非严格解析零影响。
	Session string `json:"session,omitempty"`
	DirRaw  string `json:"dir_raw,omitempty"`
	// Probe 尾加（2026-11-13）：探针自测/真实拦截来源标记（判定见
	// ProbeEnvVar）。omitempty：非探针行不写该字段——旧行缺字段反序列化
	// 天然 false，读取侧零迁移。
	Probe bool `json:"probe,omitempty"`
}

// RecordHit 追加一条命中留痕到 hitsPath（cmd 层传
// filepath.Join(filepath.Dir(dataDir), "guard-hits.jsonl")——--data 是 db
// 目录，留痕放其父=数据根）。cmd 截 500 rune；cwd 记该次判定的 cwd 基准
// 原值（guard hook=stdin payload.Cwd；agent 侧=cfg.WorkDir；hint 同
// payload）；paths 恒数组（nil 归一为空数组，消费端免判 null）。任何错误
// 静默返回。
//
// 性能（tester 实测）：MkdirAll（已存在时微秒级）+OpenFile 固有成本合计
// ~12ms——deny/ask 出口与 allow_paths 白名单放行（action=allow，挂机审计）
// 支付，常规放行零留痕开销，毫秒级满足 hook 预算（领域致命项 4）；留痕
// 不 fsync（telemetry 非 changelog 语义）。
func RecordHit(hitsPath, rule, action string, paths []string, project, cmd, cwd, session, dirRaw string) {
	if strings.TrimSpace(hitsPath) == "" {
		return
	}
	if paths == nil {
		paths = []string{}
	}
	b, err := json.Marshal(hitRecord{
		Ts:      time.Now().Format(time.RFC3339),
		Rule:    rule,
		Action:  action,
		Paths:   paths,
		Project: project,
		Cmd:     truncateRunes(cmd, hitCmdMaxRunes),
		Cwd:     cwd,
		Session: session,
		DirRaw:  dirRaw,
		// 宽松判定：值非空即真，不校验恒等 "1"——防探针脚本拼值形态差异
		//（"true"/"yes" 等）漏标；漏标代价=探针命中混入真实拦截统计。
		Probe: os.Getenv(ProbeEnvVar) != "",
	})
	if err != nil {
		return
	}
	// 数据根可能尚未建（新机首次 hook 先于 install 预建）——静默补目录，
	// 防观测闭环因目录缺失静默丢数据；失败仍静默。
	_ = os.MkdirAll(filepath.Dir(hitsPath), 0o755)
	f, err := os.OpenFile(hitsPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n')) // 写失败静默（fail-open）
}
