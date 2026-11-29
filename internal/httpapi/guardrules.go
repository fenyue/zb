// guardrules.go 实现围栏规则管理 API（B2 设计定稿 4 serve 侧）：
// GET /api/guard/rules 列内置规则（开关状态）+用户规则+hints，每规则附
// guard-hits 聚合命中数；POST /api/guard/rules（X-ZB-Token，withWriteToken
// 已统一校验）七动作 toggle_builtin/add_user/toggle_user/remove_user/
// add_allow/remove_allow/update_allow（末三者白名单面，update 含自动目录
// 识别，2026-11-18）。
// 读写均走 internal/guard 的 LoadRules/SaveRules/ValidateUserRule（写路径
// 单入口不变量：serve API 与 CLI zb rule 共用甲侧原子写函数）。
package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"zb/internal/guard"
)

// guardRulesMu 串行化规则文件的读-改-写全临界区（POST handler 与 guard-rule
// 合入路径共用）：v7 tune-status 同型教训——并发双 POST 时 Windows rename
// 目标竞争 500，或败者以旧内容覆盖胜者（静默丢更新）。SaveRules 的临时
// 文件+rename 只保单次写完整性，不防 lost-update；单 serve 进程内包级
// mutex 即封闭全部写入方（GET 只读不加锁——原子 rename 保证读到新旧整份）。
var guardRulesMu sync.Mutex

// guardRulesJSON 是 GET 与 POST 回显的统一形状（前端单一渲染契约）。
type guardRulesJSON struct {
	Builtin []guardBuiltinJSON `json:"builtin"`
	// UserRules 直接序列化 guard.UserRule（全字段）+hits（httpapi 侧附注，
	// 不落规则文件——命中数是 guard-hits 的派生值非持久字段）。
	UserRules  []guardUserRuleJSON `json:"user_rules"`
	Hints      []guardHintJSON     `json:"hints"`
	AllowPaths []string            `json:"allow_paths"` // 白名单条目原样（正反斜杠均可；空态=空数组）
}

type guardBuiltinJSON struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Desc    string `json:"desc"`
	Enabled bool   `json:"enabled"`
	Hits    int    `json:"hits"`
}

type guardUserRuleJSON struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Tool     string `json:"tool"`
	Pattern  string `json:"pattern"`
	Reason   string `json:"reason"`
	LessonID *int   `json:"lesson_id"`
	Enabled  bool   `json:"enabled"`
	Source   string `json:"source"`
	Created  string `json:"created"`
	HitsNote string `json:"hits_note,omitempty"`
	Hits     int    `json:"hits"`
}

type guardHintJSON struct {
	ID        string `json:"id"`
	Signature string `json:"signature"`
	Context   string `json:"context"`
	LessonID  *int   `json:"lesson_id"`
	Enabled   bool   `json:"enabled"`
	Hits      int    `json:"hits"`
}

// guardRulesDataRoot 从 ops 布局推导数据根（guard-rules.json 与
// guard-hits.jsonl 同级；与 guardHitsPath 同式逆向）。
func guardRulesDataRoot(root string) string {
	return filepath.Dir(root)
}

// guardRulesSnapshot 读规则文件+聚合命中数组装完整清单。文件缺失/坏 JSON
// 均返回内置清单+空用户面（观测语义：坏文件只影响管理面写入——POST 侧
// fail-closed 拒绝覆盖，GET 侧 fail-open 照常展示内置）。
func guardRulesSnapshot(dataRoot string) guardRulesJSON {
	rf, _ := guard.LoadRules(dataRoot) // 读失败=零值（内置照常，用户面空）
	counts, _ := guard.AggregateHits(dataRoot)
	out := guardRulesJSON{
		Builtin:    []guardBuiltinJSON{},
		UserRules:  []guardUserRuleJSON{},
		Hints:      []guardHintJSON{},
		AllowPaths: []string{},
	}
	for _, b := range guard.BuiltinRules() {
		// enabled 与判定层同源（BuiltinDisabled），防 UI 显示启用而实际禁用。
		// 清单只出自 BuiltinRules()：已退役规则的存量覆盖键不外显。
		out.Builtin = append(out.Builtin, guardBuiltinJSON{
			ID: b.ID, Kind: b.Kind, Desc: b.Desc, Enabled: !rf.BuiltinDisabled(b.ID), Hits: counts[b.ID],
		})
	}
	for _, r := range rf.UserRules {
		out.UserRules = append(out.UserRules, guardUserRuleJSON{
			ID: r.ID, Kind: r.Kind, Tool: r.Tool, Pattern: r.Pattern, Reason: r.Reason,
			LessonID: r.LessonID, Enabled: r.Enabled, Source: r.Source, Created: r.Created,
			HitsNote: r.HitsNote, Hits: counts[r.ID],
		})
	}
	for _, h := range rf.Hints {
		out.Hints = append(out.Hints, guardHintJSON{
			ID: h.ID, Signature: h.Signature, Context: h.Context, LessonID: h.LessonID,
			Enabled: h.Enabled, Hits: counts[h.ID],
		})
	}
	out.AllowPaths = append(out.AllowPaths, rf.AllowPaths...)
	return out
}

// handleGuardRulesGet 是 GET /api/guard/rules：完整清单（免 token——本机
// 只读，与 /api/guard/hits 同口径）。
func (a *API) handleGuardRulesGet(w http.ResponseWriter, r *http.Request) {
	if a.ops == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ops 未配置"})
		return
	}
	writeJSON(w, http.StatusOK, guardRulesSnapshot(guardRulesDataRoot(a.ops.dirs.Root)))
}

// handleGuardRulesPost 是 POST /api/guard/rules（withWriteToken 已校验
// X-ZB-Token）：body {action, id?, enabled?, rule?}。校验次序对齐 schedule
// 写样板：decodeJSONBody → 参数 400 → LoadRules（存在但坏=fail-closed 500
// 拒绝覆盖）→ 变更 → SaveRules → 回显完整清单。Load→Save 全临界区持
// guardRulesMu（并发丢更新防护，见该变量注释）；文件缺失的首写注入种子
// hints（修复轮 2：serve 侧首建骨架同 install 口径，hint hook 不空转）。
func (a *API) handleGuardRulesPost(w http.ResponseWriter, r *http.Request) {
	if a.ops == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ops 未配置"})
		return
	}
	var body struct {
		Action  string         `json:"action"`
		ID      string         `json:"id"`
		Enabled *bool          `json:"enabled"`
		Rule    guard.UserRule `json:"rule"`
		Path    string         `json:"path"`     // add_allow|remove_allow|update_allow 的白名单条目
		NewPath string         `json:"new_path"` // update_allow 的新路径
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}
	dataRoot := guardRulesDataRoot(a.ops.dirs.Root)
	guardRulesMu.Lock()
	defer guardRulesMu.Unlock()
	// 写路径 fail-closed（甲侧契约）：文件存在但坏=拒绝写防覆盖（与 CLI
	// add 同判据）；不存在=骨架起步（首写含种子 hints——文件已存在但
	// hints 被用户清空的场景不复活，与 install 幂等纪律一致）。
	rf, err := guard.LoadRules(dataRoot)
	if err != nil && guard.RulesFileExists(dataRoot) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err != nil && !guard.RulesFileExists(dataRoot) {
		rf.Hints = guard.SeedHints()
	}
	switch body.Action {
	case "toggle_builtin":
		if body.ID == "" || body.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "toggle_builtin 需要 id 与 enabled"})
			return
		}
		if !builtinKnown(body.ID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未知内置规则 id: " + body.ID})
			return
		}
		if rf.BuiltinOverrides == nil {
			rf.BuiltinOverrides = map[string]guard.BuiltinOverride{}
		}
		rf.BuiltinOverrides[body.ID] = guard.BuiltinOverride{Enabled: *body.Enabled}
	case "add_user":
		rule := body.Rule
		if rule.ID == "" {
			rule.ID = rf.AllocateUserID()
		}
		// id 冲突自动重分配（tune 建议起草号与既有规则撞号时保合入成功，
		// 唯一性由本入口统一保证）。AllocateUserID 写回 rf.NextID 高水位，
		// SaveRules 一并持久化（remove 后新 add 不复用旧号——甲侧修复轮 ④）。
		if idTaken(rf.UserRules, rule.ID) {
			rule.ID = rf.AllocateUserID()
		}
		if rule.Source == "" {
			rule.Source = guard.RuleSourceManual
		}
		if rule.Created == "" {
			rule.Created = time.Now().Format(time.RFC3339)
		}
		rule.Enabled = true // 新增即启用（停用无意义——不想要就别加）
		if err := guard.ValidateUserRule(rule, rf.UserRules); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		rf.UserRules = append(rf.UserRules, rule)
	case "toggle_user":
		if body.ID == "" || body.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "toggle_user 需要 id 与 enabled"})
			return
		}
		found := false
		for i := range rf.UserRules {
			if rf.UserRules[i].ID == body.ID {
				rf.UserRules[i].Enabled = *body.Enabled
				found = true
				break
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "用户规则不存在: " + body.ID})
			return
		}
	case "remove_user":
		if body.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "remove_user 需要 id"})
			return
		}
		kept := rf.UserRules[:0]
		found := false
		for _, ur := range rf.UserRules {
			if ur.ID == body.ID {
				found = true
				continue
			}
			kept = append(kept, ur)
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "用户规则不存在: " + body.ID})
			return
		}
		rf.UserRules = kept
	case "add_allow":
		// 重定向前缀先剥：`2>/dev/null`、`1>>/x`、`&>/x` 的语义目标是其后裸
		// 路径，判定面目标恒为剥离形态（与 CLI cmdRuleAllowAdd 同口径，
		// 2026-10-30）。无文件目标的形态（fd 复制/输入重定向/管道）拒收。
		path := strings.TrimSpace(body.Path)
		switch core, form := guard.ParseAllowEntry(path); form {
		case guard.FormWriteRedir:
			path = core
		case guard.FormPlain:
			// 纯路径，原样
		case guard.FormFdDup:
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "path 不是文件路径形态（fd 复制/关闭如 2>&1 无文件目标；空设备族已内置放行）: " + body.Path,
			})
			return
		case guard.FormInputRedir:
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "path 是输入重定向（<、<<、<<<），白名单只豁免写/删目标: " + body.Path,
			})
			return
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "path 不是文件路径形态（管道或流标记无文件目标）: " + body.Path,
			})
			return
		}
		if err := validateAllowPath(path); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		path = autoDirSuffix(path)
		if _, found := allowPathIndex(rf.AllowPaths, path); found {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "白名单条目已存在: " + path})
			return
		}
		rf.AllowPaths = append(rf.AllowPaths, path)
	case "remove_allow":
		if strings.TrimSpace(body.Path) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "remove_allow 需要 path"})
			return
		}
		idx, found := allowPathIndex(rf.AllowPaths, body.Path)
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "白名单条目不存在: " + body.Path})
			return
		}
		rf.AllowPaths = append(rf.AllowPaths[:idx], rf.AllowPaths[idx+1:]...)
	case "update_allow":
		// 原位改写（2026-11-18 用户诉求「加错了还得删除重新加」）：单次
		// 读-改-写+单次 SaveRules 原子落盘，严禁 remove+add 两步（中途
		// 失败=条目丢失）；顺序保持原位。新路径走与 add_allow 完全相同的
		// 校验+自动目录识别；判重排除自身（等价条目身份在全列表恒唯一，
		// 由 add/update 双判重保证，故 allowPathIndex 首命中即充分）。
		np := strings.TrimSpace(body.NewPath)
		if strings.TrimSpace(body.Path) == "" || np == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "update_allow 需要 path 与 new_path"})
			return
		}
		idx, found := allowPathIndex(rf.AllowPaths, body.Path)
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "白名单条目不存在: " + body.Path})
			return
		}
		switch core, form := guard.ParseAllowEntry(np); form {
		case guard.FormWriteRedir:
			np = core
		case guard.FormPlain:
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "new_path 不是文件路径形态（管道/fd 复制/输入重定向无文件目标）: " + body.NewPath,
			})
			return
		}
		if err := validateAllowPath(np); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		np = autoDirSuffix(np)
		if j, clash := allowPathIndex(rf.AllowPaths, np); clash && j != idx {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "白名单条目已存在: " + np})
			return
		}
		rf.AllowPaths[idx] = np
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "action 须为 toggle_builtin|add_user|toggle_user|remove_user|add_allow|remove_allow|update_allow",
		})
		return
	}
	if err := guard.SaveRules(dataRoot, rf); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, guardRulesSnapshot(dataRoot))
}

// builtinKnown 报告 id 是否在受控内置清单（未知 id 的 override 会被判定层
// 忽略——写入侧直接拒绝，防 UI 打错字静默无效）。
func builtinKnown(id string) bool {
	for _, b := range guard.BuiltinRules() {
		if b.ID == id {
			return true
		}
	}
	return false
}

// validateAllowPath 管理面白名单路径校验（计划契约）：非空、绝对路径
// （Windows 盘符带分隔符/UNC/POSIX 斜杠）或 ~ 家目录形态；相对路径拒绝
// 400（相对语义由 guard 匹配侧兜底，管理面不收）。
func validateAllowPath(p string) error {
	p = strings.TrimSpace(p)
	if p == "" {
		return fmt.Errorf("path 不能为空")
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return nil
	}
	// 盘符绝对形态要求第三字符是分隔符：C:\x、C:/x（C:x 是盘相对形态非绝对）。
	if len(p) >= 3 && p[1] == ':' && isASCIILetterByte(p[0]) && (p[2] == '/' || p[2] == '\\') {
		return nil
	}
	if strings.HasPrefix(p, `\\`) {
		return nil // UNC
	}
	if len(p) > 1 && strings.HasPrefix(p, "/") {
		return nil // POSIX/MSYS 绝对（/e/x、/tmp）
	}
	return fmt.Errorf("path 须为绝对路径或 ~/ 家目录形态（相对路径拒绝）: %s", p)
}

func isASCIILetterByte(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// allowPathIndex 按（目录性，normalize 形态）身份查找 allow_paths 条目，
// 返回下标（与 CLI findAllowEntry 同口径；normalize 传空 projectRoot——
// 管理面条目已限绝对/~/ 形态）。两侧都先剥重定向前缀，保证 `2>/dev/null`
// 与 `/dev/null` 是同一身份（判重与删除一致）。
func allowPathIndex(entries []string, path string) (int, bool) {
	path = strings.TrimSpace(path)
	if core, changed := guard.StripRedirPrefix(path); changed {
		path = core
	}
	dir := guard.AllowDirEntry(path)
	norm := guard.NormalizeAllowEntry(path, "")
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

// autoDirSuffix 管理面自动目录识别（2026-11-18 用户诉求「不要每次都加 /」）：
// 路径在文件系统上存在且是目录 → 补与主体一致的分隔符（含 `\` 用 `\`，
// 否则 `/`），UI 免手动加尾分隔符；不存在或是文件 → 原样（未来路径语义
// 保留，仍以尾分隔符手动表达目录前缀；~/ 与 MSYS /e/x 形态 stat 不到
// 自然落原样分支）。仅 httpapi 通道（UI 交互场景），CLI 保持原样不动。
func autoDirSuffix(p string) string {
	if p == "" || strings.HasSuffix(p, "/") || strings.HasSuffix(p, `\`) {
		return p
	}
	fi, err := os.Stat(p)
	if err != nil || !fi.IsDir() {
		return p
	}
	if strings.Contains(p, `\`) {
		return p + `\`
	}
	return p + "/"
}

func idTaken(rules []guard.UserRule, id string) bool {
	for _, r := range rules {
		if r.ID == id {
			return true
		}
	}
	return false
}

// （guard-rule「采纳即合入」通道已于 2026-09-14 拍板退役：起草零产出，
// mergeGuardRuleSuggest/extractRuleJSON/equivalentUserRule 随之删除；
// guardRulesMu 仍服务 POST handler 的规则管理读写。历史 pending 无未决
// guard-rule 条目，由人工处置。）
