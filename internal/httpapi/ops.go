// ops.go 实现 /api/ops/*（定时整理任务，T4）：配置读写、API key 落盘
// （永不回显——GET 只回 api_key_set 布尔）、手动触发（异步+运行中 409）、
// 报告列表/本体（防穿越）、结构化统计三视图与消耗徽标。
// total 是全时段全库 token 总额（ZCode db 直读原始 SUM——含幻影行的
// 计费口径）；ops（运维会话消耗）从 runs.jsonl 聚合（directory=workdir
// 回填的 in/out）。
package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"zb/internal/analyze"
	"zb/internal/ops"
)

// decodeJSONBody 解析 1MB 上限的 JSON 请求体（非法 JSON/超限 400 并
// 返回错误；与 handlePromote 同款防御）。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体须为 JSON: " + err.Error()})
		return err
	}
	return nil
}

// opsService 汇聚 ops 端点的数据源（目录布局+触发入口）。
type opsService struct {
	dirs   ops.Dirs
	runner *ops.Runner
}

type opsTotalsJSON struct {
	In         int64 `json:"in"`
	Out        int64 `json:"out"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Reasoning  int64 `json:"reasoning"`
}

type opsRunJSON struct {
	Date  string `json:"date"`
	In    int64  `json:"in"`
	Out   int64  `json:"out"`
	Total int64  `json:"total"`
}

type opsCumulativeJSON struct {
	Runs  int   `json:"runs"`
	In    int64 `json:"in"`
	Out   int64 `json:"out"`
	Total int64 `json:"total"`
}

type opsJSON struct {
	Last       opsRunJSON        `json:"last"`
	Cumulative opsCumulativeJSON `json:"cumulative"`
}

type opsSummaryJSON struct {
	Total opsTotalsJSON `json:"total"`
	Ops   opsJSON       `json:"ops"`
}

// handleOpsSummary 是 GET /api/ops/summary：全页 topbar 消耗徽标数据源。
// total 取 usage_snapshot 快照全量聚合（2026-09-21 方案 A：与 /api/usage
// ?days=all 同源同口径=历史累计账本。此前直读 ZCode db 会随客户端 30 天
// 滚动清理缩水，实证与用量页差 886M/14.4%——差额主体为客户端已删、快照
// 留档的幽灵会话；快照为真实口径，幻影行 token 已剔除出 token 列）。
// 快照在 zkb store 恒可读，不依赖 ZCode db 配置；ops 部分从 runs.jsonl
// 聚合（与 db 无关照常返回已记录的运维消耗）。
func (a *API) handleOpsSummary(w http.ResponseWriter, r *http.Request) {
	rows, err := a.store.ReadUsageSnapshots()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var tot opsTotalsJSON
	for _, s := range rows {
		tot.In += s.TokIn
		tot.Out += s.TokOut
		tot.CacheRead += s.CacheRead
		tot.CacheWrite += s.CacheWrite
		tot.Reasoning += s.Reasoning
	}
	writeJSON(w, http.StatusOK, opsSummaryJSON{
		Total: tot,
		Ops:   a.opsSummaryFromRuns(),
	})
}

// opsSummaryFromRuns 从 runs.jsonl 聚合运维消耗：last=最近一次 success，
// cumulative=全部 success 累计。ops 未启用（a.ops nil）返回零值。
func (a *API) opsSummaryFromRuns() opsJSON {
	var out opsJSON
	if a.ops == nil {
		return out
	}
	runs, err := ops.ListRuns(a.ops.dirs)
	if err != nil {
		log.Printf("httpapi: 读 runs 记录（徽标 ops 部分按零值）: %v", err)
		return out
	}
	for _, rec := range runs {
		if rec.Status != "success" {
			continue
		}
		out.Cumulative.Runs++
		out.Cumulative.In += rec.In
		out.Cumulative.Out += rec.Out
		out.Cumulative.Total += rec.Total
		out.Last = opsRunJSON{Date: rec.Date, In: rec.In, Out: rec.Out, Total: rec.Total}
	}
	return out
}

// ---- 定时配置 ----

// scheduleTaskJSON 是 tasks 数组元素的回显形状。
type scheduleTaskJSON struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Time    string `json:"time"`
}

type scheduleJSON struct {
	// Enabled/Time 是 integrate 任务的兼容镜像（现有 /review 页 app.js 只
	// 读顶层字段；M4 前端改版后再评估撤除）。
	Enabled         bool               `json:"enabled"`
	Time            string             `json:"time"`
	Tasks           []scheduleTaskJSON `json:"tasks"`
	APIKeySet       bool               `json:"api_key_set"`
	LastRun         string             `json:"last_run"`
	LastStatus      string             `json:"last_status"`
	Model           string             `json:"model"`
	BaseURL         string             `json:"base_url"`
	MaxTurns        int                `json:"max_turns"`
	BudgetTokens    int64              `json:"budget_tokens"`
	DisallowedTools []string           `json:"disallowed_tools"`
	RepoDir         string             `json:"repo_dir"` // 空=自动探测
}

// timeRe 是 HH:MM 严格格式（页面 time input 契约）。
var timeRe = regexp.MustCompile(`^\d{2}:\d{2}$`)

// validTime 校验 HH:MM（格式+范围）。
func validTime(s string) bool {
	if !timeRe.MatchString(s) {
		return false
	}
	h, _ := strconv.Atoi(s[:2])
	m, _ := strconv.Atoi(s[3:5])
	return h >= 0 && h <= 23 && m >= 0 && m <= 59
}

// scheduleConfigJSON 把合并缺省后的 config 转为回显形状（api_key 等
// secret 字段不在其中——密钥永不回显，只回 api_key_set 布尔）。顶层
// enabled/time 镜像 integrate 任务行（旧客户端兼容契约）。
func scheduleConfigJSON(cfg ops.Config) scheduleJSON {
	out := scheduleJSON{
		Model: cfg.Model, BaseURL: cfg.BaseURL,
		MaxTurns: cfg.MaxTurns, BudgetTokens: cfg.BudgetTokens,
		DisallowedTools: cfg.DisallowedTools,
		RepoDir:         cfg.RepoDir,
		Tasks:           make([]scheduleTaskJSON, 0, len(cfg.Tasks)),
	}
	for _, tc := range cfg.Tasks {
		out.Tasks = append(out.Tasks,
			scheduleTaskJSON{Name: tc.Name, Enabled: tc.Enabled, Time: tc.Time})
	}
	if tc := cfg.Task(ops.TaskIntegrate); tc != nil {
		out.Enabled, out.Time = tc.Enabled, tc.Time
	}
	return out
}

// fillScheduleDerived 装配 schedule 回显的派生字段（api_key_set/last_run/
// last_status），GET 与 POST 共用——两端口径必须完全一致（F4：POST 曾直接
// 回 scheduleConfigJSON，派生字段恒零值，"已配 key/有记录"状态假象）。
// LoadSecret 失败按 api_key_set=false（与未设置同语义：密钥状态是回显
// 信息而非错误源，不新增错误路径）；ListRuns 失败按空（fail-open，日志观察）。
func fillScheduleDerived(dirs ops.Dirs, out *scheduleJSON) {
	if sec, err := ops.LoadSecret(dirs); err == nil {
		out.APIKeySet = sec.APIKey != ""
	} else {
		// fail-open 但不零观测：损坏与未设置在页面上同形，日志是唯一区分通道。
		log.Printf("httpapi: 读 ops secret 失败（api_key_set 按 false）: %v", err)
	}
	if runs, err := ops.ListRuns(dirs); err == nil && len(runs) > 0 {
		out.LastRun, out.LastStatus = runs[len(runs)-1].Started, runs[len(runs)-1].Status
	} else if err != nil {
		log.Printf("httpapi: 读 runs 记录（schedule 状态按空）: %v", err)
	}
}

// requireOps 是 ops 端点的公共前置（未启用 503）。
func (a *API) requireOps(w http.ResponseWriter) *opsService {
	if a.ops == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ops 未启用（serve 未配置）"})
		return nil
	}
	return a.ops
}

// handleOpsScheduleGet 是 GET /api/ops/schedule：配置回显+状态。
// api_key 永不回显（只回 api_key_set）；last_run/last_status 取 runs.jsonl
// 最后一条（任意状态）。
func (a *API) handleOpsScheduleGet(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	cfg, err := ops.LoadConfig(svc.dirs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := scheduleConfigJSON(cfg)
	fillScheduleDerived(svc.dirs, &out)
	writeJSON(w, http.StatusOK, out)
}

// handleOpsSchedulePost 是 POST /api/ops/schedule：部分更新（缺省字段
// 保持旧值），原子落盘（scheduler 每分钟重读即时生效）。任务维度：tasks
// 数组按 name 匹配更新 enabled/time（未知 name 400）；顶层 enabled/time
// 是旧客户端兼容通道——映射到 integrate 任务（与 tasks 同时出现时后者后
// 应用，可覆盖）。
func (a *API) handleOpsSchedulePost(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	var body struct {
		Enabled         *bool                `json:"enabled"`
		Time            *string              `json:"time"`
		Tasks           *[]scheduleTaskPatch `json:"tasks"`
		Model           *string              `json:"model"`
		BaseURL         *string              `json:"base_url"`
		MaxTurns        *int                 `json:"max_turns"`
		BudgetTokens    *int64               `json:"budget_tokens"`
		DisallowedTools *[]string            `json:"disallowed_tools"`
		RepoDir         *string              `json:"repo_dir"`
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}
	if body.MaxTurns != nil && *body.MaxTurns < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_turns 须为非负整数（0=恢复缺省 40）"})
		return
	}
	if body.BudgetTokens != nil && *body.BudgetTokens < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "budget_tokens 须为非负整数（0=恢复缺省 500000）"})
		return
	}
	// 任务补丁先整体校验（任一非法即 400——不留半应用状态）。
	for _, tp := range derefTasks(body.Tasks) {
		if tp.Name != ops.TaskIntegrate && tp.Name != ops.TaskTune {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未知任务名: " + tp.Name})
			return
		}
		if tp.Time != nil && !validTime(*tp.Time) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "任务 " + tp.Name + " 的 time 须为 HH:MM（00:00-23:59）"})
			return
		}
	}
	cfg, err := ops.LoadConfig(svc.dirs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if body.Time != nil {
		if !validTime(*body.Time) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "time 须为 HH:MM（00:00-23:59）"})
			return
		}
		if tc := cfg.Task(ops.TaskIntegrate); tc != nil {
			tc.Time = *body.Time
		}
	}
	if body.Enabled != nil {
		if tc := cfg.Task(ops.TaskIntegrate); tc != nil {
			tc.Enabled = *body.Enabled
		}
	}
	for _, tp := range derefTasks(body.Tasks) {
		tc := cfg.Task(tp.Name)
		if tc == nil {
			continue // 校验已挡未知名；防御（Normalize 后已知任务恒存在）
		}
		if tp.Time != nil {
			tc.Time = *tp.Time
		}
		if tp.Enabled != nil {
			tc.Enabled = *tp.Enabled
		}
	}
	if body.Model != nil {
		cfg.Model = *body.Model
	}
	if body.BaseURL != nil {
		cfg.BaseURL = *body.BaseURL
	}
	if body.MaxTurns != nil {
		cfg.MaxTurns = *body.MaxTurns
	}
	if body.BudgetTokens != nil {
		cfg.BudgetTokens = *body.BudgetTokens
	}
	if body.DisallowedTools != nil {
		cfg.DisallowedTools = *body.DisallowedTools
	}
	if body.RepoDir != nil {
		cfg.RepoDir = *body.RepoDir
	}
	cfg.Normalize() // 空/零值统一回落缺省（回显与下次落盘口径一致）
	if err := ops.SaveConfig(svc.dirs, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// 派生字段与 GET 共用装配（F4）：保存成功即回真实状态，不回零值假象。
	out := scheduleConfigJSON(cfg)
	fillScheduleDerived(svc.dirs, &out)
	writeJSON(w, http.StatusOK, out)
}

// scheduleTaskPatch 是 tasks 数组元素的部分更新形状（enabled/time 均可选，
// name 必填）。
type scheduleTaskPatch struct {
	Name    string  `json:"name"`
	Enabled *bool   `json:"enabled"`
	Time    *string `json:"time"`
}

// derefTasks 解开可选 tasks 指针（nil → 空切片，统一遍历写法）。
func derefTasks(ts *[]scheduleTaskPatch) []scheduleTaskPatch {
	if ts == nil {
		return nil
	}
	return *ts
}

// handleOpsAPIKey 是 POST /api/ops/apikey：落 secret.json（0600）。
// GET 永不回显——本端点只注册了 POST，密文只在拉起子进程时经 env 注入。
func (a *API) handleOpsAPIKey(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	var body struct {
		APIKey string `json:"api_key"`
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}
	if strings.TrimSpace(body.APIKey) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "api_key 必填非空"})
		return
	}
	if err := ops.SaveSecret(svc.dirs, ops.Secret{APIKey: body.APIKey}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_key_set": true})
}

// handleOpsRun 是 POST /api/ops/run：异步触发（goroutine——HTTP 断开不
// 中断长任务）。body 可选 {"task":"integrate|tune"}（缺省 integrate，空
// body 兼容旧客户端）。integrate/tune 均为确定性引擎零 key——无 key 照跑
// （api_key 仅 impl 需要，2026-09-14 设计终态 D）。已有任务在跑 409。
func (a *API) handleOpsRun(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	// body 可选：手读判空（decodeJSONBody 对空 body 报错，此处语义允许无 body）。
	var body struct {
		Task string `json:"task"`
	}
	if r.Body != nil {
		data, rerr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if rerr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "读请求体失败"})
			return
		}
		if len(bytes.TrimSpace(data)) > 0 {
			if jerr := json.Unmarshal(data, &body); jerr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体须为 JSON: " + jerr.Error()})
				return
			}
		}
	}
	task := body.Task
	if task == "" {
		task = ops.TaskIntegrate
	}
	if task != ops.TaskIntegrate && task != ops.TaskTune {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未知任务名: " + task})
		return
	}
	if svc.runner.Running() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "整理任务正在运行中（手动触发与定时互斥）"})
		return
	}
	go func() {
		// panic 不得杀整个 serve：手动 goroutine 绕过 net/http per-conn
		// recover，拦在 goroutine 边界记日志，serve 继续服务。
		defer func() {
			if r := recover(); r != nil {
				log.Printf("httpapi: ops %s 手动触发 panic: %v", task, r)
			}
		}()
		// RunCtx（serve 生命周期 ctx）而非 r.Context()：请求返回后 ctx 即
		// 取消，会把 30min 整理任务提前杀掉；serve 退出链 cancel 它——手动
		// goroutine 不入 wg，不 kill 会孤儿化（node 子进程可能正在改源码）。
		rec := svc.runner.Run(svc.runner.RunCtx(), task, true)
		log.Printf("httpapi: ops %s 手动触发完成: status=%s exit=%d note=%q", task, rec.Status, rec.Exit, rec.Note)
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true, "task": task})
}

// ---- 报告 ----

type reportRunJSON struct {
	Session string `json:"session"`
	Model   string `json:"model"` // runs.jsonl 无 model 字段，空串（前端空段省略）
	Tokens  int64  `json:"tokens"`
	Time    string `json:"time"`
}

type reportItemJSON struct {
	Task  string          `json:"task"` // 归一任务名（旧格式文件归 integrate）
	Date  string          `json:"date"`
	Title string          `json:"title"`
	File  string          `json:"file"`
	Size  int64           `json:"size"`
	Runs  []reportRunJSON `json:"runs,omitempty"`
}

// reportNameRe 解析报告文件名：<task>-<date>（M1 起）或 <date>（旧格式，
// 归 integrate）。非两者之一的命名（agent 私自改名）不进列表。
var reportNameRe = regexp.MustCompile(`^(?:(integrate|tune)-)?(\d{4}-\d{2}-\d{2})$`)

// handleOpsReports 是 GET /api/ops/reports[?task=]：扫 reports/ 目录 *.html，
// date 降序（同 date 按 task 名序稳定）。title 取 HTML <title>（前 4KB 内），
// 缺省文件名。?task= 过滤（非 integrate/tune 400）。
func (a *API) handleOpsReports(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	qtask := r.URL.Query().Get("task")
	if qtask != "" && qtask != ops.TaskIntegrate && qtask != ops.TaskTune {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "task 须为 integrate 或 tune"})
		return
	}
	entries, err := os.ReadDir(svc.dirs.Reports)
	if os.IsNotExist(err) {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	runs, lerr := ops.ListRuns(svc.dirs) // runs 缺失只影响 pills，不阻塞列表
	if lerr != nil {
		log.Printf("httpapi: 读 runs 失败（pills 降级为空）: %v", lerr)
	}
	// pills 按任务+日期匹配（领域致命项 4：双任务同日互不混挂）。
	runTask := func(t string) string {
		if t == "" {
			return ops.TaskIntegrate // 旧 runs 行无 task 字段
		}
		return t
	}
	runsByKey := map[string][]reportRunJSON{}
	for _, rec := range runs {
		key := runTask(rec.Task) + "\x00" + rec.Date
		runsByKey[key] = append(runsByKey[key], reportRunJSON{
			Session: rec.SessionID, Tokens: rec.Total, Time: rec.Started})
	}
	out := []reportItemJSON{} // 空目录回 []（非 null——前端 items.length 断言依赖）
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".html") {
			continue
		}
		m := reportNameRe.FindStringSubmatch(strings.TrimSuffix(name, ".html"))
		if m == nil {
			continue // 非 <task>-<date>/<date> 命名不进列表
		}
		task, date := m[1], m[2]
		if task == "" {
			task = ops.TaskIntegrate // 旧格式（M1 前产物）归 integrate
		}
		if qtask != "" && qtask != task {
			continue
		}
		path := filepath.Join(svc.dirs.Reports, name)
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, reportItemJSON{
			Task: task, Date: date, Title: reportTitle(path, date),
			File: "reports/" + name, Size: fi.Size(), Runs: runsByKey[task+"\x00"+date],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date
		}
		return out[i].Task < out[j].Task
	})
	writeJSON(w, http.StatusOK, out)
}

// reportTitle 读报告头部抽 <title>（4KB 预算——自包含报告 head 在前部）；
// 读失败/无 title 回退文件名。正则大小写无关匹配在原串上取子串（ToLower
// 的 Unicode 展宽会使索引偏移，如 'İ'→"i̇"）。
var titleRe = regexp.MustCompile(`(?is)<title[^>]*>([^<]*)</title>`)

func reportTitle(path, fallback string) string {
	f, err := os.Open(path)
	if err != nil {
		return fallback
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	if m := titleRe.FindStringSubmatch(string(buf[:n])); m != nil {
		if v := strings.TrimSpace(m[1]); v != "" {
			return v
		}
	}
	return fallback
}

// dateRe 是报告日期严格格式（防穿越：先验后拼路径）。
var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// handleOpsReportFile 是 GET /api/ops/reports/{date}[?task=]：text/html
// 报告本体（iframe 直连）。严格 ^\d{4}-\d{2}-\d{2}$ 校验后再拼路径——
// date 内不可能再含分隔符或 ..，杜绝穿越。M1 起产物文件名带任务前缀
// （<task>-<date>.html）；?task= 指定探测前缀（缺省 integrate 兼容旧
// URL；非法值 400，同列表端点）。旧平铺名 <date>.html 只归 integrate
// （M1 前产物只有 integrate 任务，tune 无旧格式）。
func (a *API) handleOpsReportFile(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	date := r.PathValue("date")
	if !dateRe.MatchString(date) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date 须为 YYYY-MM-DD"})
		return
	}
	task := r.URL.Query().Get("task")
	if task == "" {
		task = ops.TaskIntegrate
	}
	if task != ops.TaskIntegrate && task != ops.TaskTune {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "task 须为 integrate 或 tune"})
		return
	}
	var probes []string
	if task == ops.TaskTune {
		probes = []string{ops.TaskTune + "-" + date + ".html"}
	} else {
		probes = []string{
			ops.TaskIntegrate + "-" + date + ".html", // 新格式（M1 起）
			date + ".html",                           // 旧格式（迁移前产物，仅 integrate）
		}
	}
	var data []byte
	served := false
	for _, name := range probes {
		b, err := os.ReadFile(filepath.Join(svc.dirs.Reports, name))
		if err == nil {
			data, served = b, true
			break
		}
		if !os.IsNotExist(err) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	if !served {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "报告不存在: " + date})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 报告契约本就内联 CSS、禁外链禁脚本：CSP 显式封死外部资源与脚本执行
	// （纵深防御——iframe sandbox 双保险，见前端 report-frame）。
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	if _, err := w.Write(data); err != nil {
		log.Printf("httpapi: 写报告 %s: %v", date, err)
	}
}

// ---- tune 建议闭环（采纳/忽略） ----

// handleOpsTuneSuggestList 是 GET /api/ops/tune-suggest：列 pending/ 下全部
// tune-suggest-<date>.json 合并状态（date 降序；单文件坏只跳过=fail-open），
// 顶层附 impl_running（impl 锁在跑=前端「处理中」徽标）。无建议文件时
// suggests 为空数组（前端按报告日期对齐，缺日期走占位分支）。
func (a *API) handleOpsTuneSuggestList(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	list, err := ops.LoadTuneSuggests(svc.dirs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ImplRunning bool              `json:"impl_running"`
		Suggests    []ops.TuneSuggest `json:"suggests"`
	}{ops.ImplRunning(svc.dirs, time.Now()), list})
}

// handleOpsTuneSuggestPost 是 POST /api/ops/tune-suggest：body {date,id,
// status}，流转目标建议项状态（外层 withWriteToken 已校验 X-ZB-Token；
// status 仅 accepted|ignored——终态由 impl 任务回写）。校验次序对齐
// schedule 写样板：decodeJSONBody → 参数 400 → 落盘 → 回显。
//
// D2c 采纳即自动实现：置 accepted 成功且 secret 有 key → 异步（goroutine）
// 拉起 impl 任务（独立 workdir/锁文件去重，禁碰 tune/integrate 互斥语义，
// 领域致命项 7）；锁在跑=只入队（本次 accepted 会被在跑任务按「清积压」
// 契约吃掉）；agent 返回即 defer 删锁（致命项 8）。回显在建议形状上附
// triggered（started|queued|no-key|none）与 queued 布尔。
func (a *API) handleOpsTuneSuggestPost(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	var body struct {
		Date   string `json:"date"`
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}
	if body.Date == "" || body.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date 与 id 必填"})
		return
	}
	if !dateRe.MatchString(body.Date) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date 须为 YYYY-MM-DD"})
		return
	}
	if !ops.ValidSuggestUserStatus(body.Status) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "status 须为 accepted|ignored"})
		return
	}
	sugg, err := ops.SetTuneSuggestStatus(svc.dirs, body.Date, body.ID, body.Status)
	if err != nil {
		switch {
		case errors.Is(err, ops.ErrSuggestNotFound), errors.Is(err, ops.ErrSuggestItemNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	// D2c 触发链：状态已落盘，触发失败不影响本次流转结果。
	// 确定性短路（文本段追加，不拉模型）：agent-rule 建议文本段确定性追加
	// 到 agents 定义（快照先行 fail-closed+幂等判重）。其余 category
	// （source-idea 等）走 impl Go agent 链。guard-rule「采纳即合入」通道
	// 已退役（2026-09-14 拍板：起草零产出，mergeGuardRuleSuggest 随之删除；
	// 历史 pending 无未决 guard-rule 条目，由人工处置，不再有新增产生）。
	trig, queued := "none", false
	merged := a.applyAgentRuleSuggest(svc, body.Date, body.ID, body.Status, &sugg)
	if !merged && body.Status == ops.SuggestAccepted {
		sec, serr := ops.LoadSecret(svc.dirs)
		if serr != nil {
			// secret 文件损坏≠未配 key：分开留日志（响应语义同为不拉起）。
			log.Printf("httpapi: 读 ops secret 失败（impl 不拉起，响应 no-key）: %v", serr)
			trig = "no-key"
		} else {
			switch {
			case sec.APIKey == "":
				trig = "no-key"
			case svc.runner == nil: // 防御：WithOps 构造恒非 nil
				trig = "no-key"
			default:
				token, ok := ops.TryAcquireImplLock(svc.dirs, time.Now())
				if !ok {
					trig, queued = "queued", true
					break
				}
				trig = "started"
				date := body.Date
				runner := svc.runner
				go func() {
					// panic 不得杀整个 serve：进程内 LLM agent loop panic 面
					// 最大，拦在 goroutine 边界记日志；defer LIFO 保证先执行
					// 下方锁释放再 recover，impl 锁不因 panic 泄漏。
					defer func() {
						if r := recover(); r != nil {
							log.Printf("httpapi: impl 任务 panic（%s）: %v", date, r)
						}
					}()
					// 进程退出（含超时/失败路径）即释放锁——致命项 8；释放按
					// token 归属校验（锁陈化被覆盖后不误删覆盖者的新锁）；
					// 崩溃残留由 15min 陈锁覆盖兜底。
					defer ops.ReleaseImplLock(runner.Dirs, token)
					if rec := runner.RunImpl(runner.RunCtx(), date, token); rec.Status != "success" {
						log.Printf("httpapi: impl 任务 %s（%s）: %s", rec.Status, date, rec.Note)
					}
				}()
			}
		}
	}
	writeJSON(w, http.StatusOK, struct {
		ops.TuneSuggest
		Triggered string `json:"triggered"`
		Queued    bool   `json:"queued"`
	}{sugg, trig, queued})
}

// agentRuleTargetRel 是 agent-rule 建议确定性应用的目标文件（agents 定义
// 目录下相对路径）。coder 是默认执行主力（错误集中源于其工具调用链），
// 固定目标保证确定性；文件缺失时放弃确定性应用走 impl 链（模型自行评估
// 落点，绝不凭空创建代理定义——空壳 .md 会被当代理注册）。
const agentRuleTargetRel = "coder.md"

// applyAgentRuleSuggest 把采纳的 agent-rule 建议确定性应用到 agents 定义
// （设计终态 B.3 采纳路由，确定性应用通道）。status==
// accepted 且 category=SuggestCatAgentRule 时：快照 agents/+skills/ 到
// backup/tune-<ts>/（快照失败拒绝应用 fail-closed——参照原 tune 自动应用
// 手法）→ 建议文本段追加到目标文件（幂等：已含同文本则跳过追加，终态
// reason 标 applied-dup）→ SetSuggestFinalStatus(implemented)。其余一切
// 情况（非 agent-rule/目录未定位/目标文件缺失/落盘失败）返回 false 走
// 常规 impl 链——不合入不是错误（fail-open）。
// sugg 是已写 accepted 的合并形状；应用成功后被覆写为 implemented 合并
// 形状（HTTP 回显直接受益）。
func (a *API) applyAgentRuleSuggest(svc *opsService, date, id, status string, sugg *ops.TuneSuggest) bool {
	if status != ops.SuggestAccepted {
		return false
	}
	var item *ops.TuneSuggestItem
	for i := range sugg.Items {
		if sugg.Items[i].ID == id {
			item = &sugg.Items[i]
			break
		}
	}
	if item == nil || item.Category != ops.SuggestCatAgentRule || strings.TrimSpace(item.Suggestion) == "" {
		return false
	}
	if svc.runner == nil { // 防御：WithOps 构造恒非 nil
		return false
	}
	agentsDir, skillsDir, _ := svc.runner.DefsDirs()
	if agentsDir == "" {
		log.Printf("httpapi: agent-rule 采纳 agents 目录未定位（走 impl 链）: id=%s", id)
		return false
	}
	// 快照先行（fail-closed）：无完整快照绝不应用自动修改。
	snap, err := ops.SnapshotDefs(svc.dirs.Backup, agentsDir, skillsDir, time.Now())
	if err != nil {
		log.Printf("httpapi: agent-rule 采纳快照失败（走 impl 链）: %v", err)
		return false
	}
	target := filepath.Join(agentsDir, agentRuleTargetRel)
	cur, err := os.ReadFile(target)
	if os.IsNotExist(err) {
		log.Printf("httpapi: agent-rule 采纳目标文件缺失（走 impl 链）: %s", target)
		return false
	}
	if err != nil {
		log.Printf("httpapi: agent-rule 采纳读目标文件失败（走 impl 链）: %v", err)
		return false
	}
	// 幂等：建议全文已在目标文件（同日重入采纳/重复应用不膨胀定义）；
	// 跨日近重复由 tune 引擎侧判重（tuneCoreExists 扫描含应用后的文本）拦截。
	if strings.Contains(string(cur), item.Suggestion) {
		merged, ferr := ops.SetSuggestFinalStatus(svc.dirs, date, id, ops.SuggestImplemented,
			"applied-dup：目标文件已含该规则文本（"+target+"）")
		if ferr != nil {
			log.Printf("httpapi: agent-rule 幂等短路终态回写失败（文本已在 %s）: %v", target, ferr)
			return true
		}
		*sugg = merged
		return true
	}
	section := fmt.Sprintf("\n\n## tune 防护规则（%s 采纳 %s）\n\n- %s\n", date, id, item.Suggestion)
	if err := appendAtomic(target, cur, []byte(section)); err != nil {
		log.Printf("httpapi: agent-rule 采纳追加落盘失败（走 impl 链）: %v", err)
		return false
	}
	merged, err := ops.SetSuggestFinalStatus(svc.dirs, date, id, ops.SuggestImplemented,
		"已追加到 "+target+"（快照 "+snap+"）")
	if err != nil {
		// 文本已追加（应用事实成立），终态回写失败只影响 /review 展示与
		// 重入判定——留日志人工核对，不回退定义文件（同 guard-rule 口径）。
		log.Printf("httpapi: agent-rule 应用后终态回写失败（文本已追加 %s）: %v", target, err)
		return true
	}
	*sugg = merged
	return true
}

// appendAtomic 把 extra 追加到 cur 后原子落盘（临时文件+rename——崩溃不
// 留半份文件；与 ops 包 atomicWrite 同手法，不跨包导出复用）。
func appendAtomic(path string, cur, extra []byte) error {
	out := make([]byte, 0, len(cur)+len(extra))
	out = append(out, cur...)
	out = append(out, extra...)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// ---- 统计三视图 ----

type statNoteJSON struct {
	Type string `json:"type"` // problem|win
	Text string `json:"text"`
}

type statRowJSON struct {
	Key       string         `json:"key"`
	Label     string         `json:"label"`
	Sessions  int            `json:"sessions"`
	Requests  int            `json:"requests"`
	In        int64          `json:"in"`
	Out       int64          `json:"out"`
	CacheRead int64          `json:"cache_read"`
	Total     int64          `json:"total"`
	Errors    int            `json:"errors"`
	ErrorRate float64        `json:"error_rate"`
	Notes     []statNoteJSON `json:"notes"`
	// v9 /sessions 合并表新增字段（仅 session scope 有值；day/all 视图零值）。
	Directory string   `json:"directory"`  // 会话工作目录（任一非空即取；旧库缺列空串 fail-open）
	Models    []string `json:"models"`     // 跨日模型去重集合（按用量降序）
	FirstDate string   `json:"first_date"` // 窗口内首次活跃日
	LastDate  string   `json:"last_date"`  // 最近活跃日（前端日期列主显）
	LastTS    int64    `json:"last_ts"`    // 最近活跃毫秒时间戳（默认排序键）
	FirstTS   int64    `json:"first_ts"`   // 窗口内首条请求毫秒时间戳（v15 日期列开始时间小字；无行 0）
}

type statsJSON struct {
	Scope string        `json:"scope"`
	Rows  []statRowJSON `json:"rows"`
	// Window 标注 session 视图的数据窗口（v10 全库口径透明度）：全库="full"；
	// 起点查询失败 fail-open 回退="fallback:30d"。day/all 视图留空（omitempty）。
	Window string `json:"window,omitempty"`
	// Total 是 session 视图 limit 分段切片前的全量行数（v11 分段读契约：
	// 前端循环收满 total 或段长<limit 即停）；day/all 视图不分段恒 0，
	// omitempty 自动省略。
	Total int `json:"total,omitempty"`
}

// statsDays 是 day 视图的回看窗口（近 7 天含今日）。session 视图 v10 起
// 改全库窗口（statsFullWindow），不再用本常量。
const statsDays = 7

// statsFallbackDays 是 session 视图全库起点查询失败时的 fail-open 回退窗口
// （近 30 天含今日）——窗口语义降级但接口不 500（响应 window 字段注明）。
const statsFallbackDays = 30

// handleOpsStats 是 GET /api/ops/stats?scope=session|day|all：zb 自聚合
// 结构化统计（不依赖 LLM）。形状对齐 mock.js 的 OPS_STATS 契约。
func (a *API) handleOpsStats(w http.ResponseWriter, r *http.Request) {
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		scope = "session"
	}
	switch scope {
	case "session":
		rows, window, err := a.statsSessionRows()
		// v11 分段读契约：limit>0 才分段（切 [offset,offset+limit)，offset<0
		// 归 0；缺省/解析失败/<=0=全量无截断，兼容旧调用与 mock）。total 恒=
		// 切片前全量行数。day/all 视图忽略两参数（不分段无 total）。
		total := len(rows)
		if err == nil {
			if limit, perr := strconv.Atoi(r.URL.Query().Get("limit")); perr == nil && limit > 0 {
				offset := 0
				if n, oerr := strconv.Atoi(r.URL.Query().Get("offset")); oerr == nil && n > 0 {
					offset = n
				}
				if offset > total {
					offset = total
				}
				end := offset + limit
				if end > total {
					end = total
				}
				rows = rows[offset:end]
			}
		}
		a.writeStatsScope(w, "session", rows, window, total, err)
	case "day":
		rows, err := a.statsDayRows()
		a.writeStatsScope(w, "day", rows, "", 0, err)
	case "all":
		rows, err := a.statsAllRows()
		a.writeStatsScope(w, "all", rows, "", 0, err)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scope 须为 session|day|all"})
	}
}

// writeStatsScope 是三视图公共出口：total 仅 session 视图携带（分段契约
// 的全量行数），day/all 恒 0（omitempty 省略）。
func (a *API) writeStatsScope(w http.ResponseWriter, scope string, rows []statRowJSON, window string, total int, err error) {
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if rows == nil {
		rows = []statRowJSON{}
	}
	// models 恒数组（全 scope 契约统一）：day/all 行不经 modelsSorted，
	// 此处单点补空片防 JSON null（前端 x.models||[] 与 mock 镜像按 [] 对齐）。
	for i := range rows {
		if rows[i].Models == nil {
			rows[i].Models = []string{}
		}
	}
	writeJSON(w, http.StatusOK, statsJSON{Scope: scope, Rows: rows, Window: window, Total: total})
}

// statsWindow 计算近 N 天（含今日）的日界列表（旧→新，本地时区）。
func statsWindow(now time.Time, days int) []string {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	out := make([]string, 0, days)
	for i := days - 1; i >= 0; i-- {
		out = append(out, today.AddDate(0, 0, -i).Format("2006-01-02"))
	}
	return out
}

// sessionAgg 是 session 视图的跨日合并累计。
type sessionAgg struct {
	row                               statRowJSON
	cacheRead                         int64
	errs, over300k, over900k, retries int
	requests                          int
	modelUse                          map[string]int64 // 模型→窗口内用量（In+Out，排序依据）
	dirSet                            bool             // directory 已取到非空值（任一非空即取）
}

// statsFullWindow 计算 session 视图的全库窗口日界列表（旧→新，本地时区）：
// 起点=ZCode db 最早请求所在自然日（analyze.MinStartedAtDate，毫秒→本地日），
// 终点=今日。起点查询失败（库空/schema 错/文件缺）fail-open 回退近
// statsFallbackDays 天并日志注明——接口不 500（用户反馈 v10：会话体检表
// 恒 7 天失真，改全库口径）。第二返回值为窗口标注（响应 window 字段）。
func (a *API) statsFullWindow(now time.Time) ([]string, string) {
	start, err := analyze.MinStartedAtDate(a.zcodeDB)
	if err != nil {
		log.Printf("httpapi: stats session 全库起点查询失败，fail-open 回退近 %d 天: %v",
			statsFallbackDays, err)
		return statsWindow(now, statsFallbackDays), fmt.Sprintf("fallback:%dd", statsFallbackDays)
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if start.After(today) { // 时钟回拨防御：起点晚于今日时窗口收敛为今日单日
		start = today
	}
	// 天数上限防御：MIN(started_at) 为脏数据（如 1970）时逐日循环会触发数万次
	// DaySessions 查询——clamp 到近 366 天（与 /usage days 参数上限同阶）。
	if cutoff := today.AddDate(-1, 0, 0); start.Before(cutoff) {
		start = cutoff
	}
	out := make([]string, 0, int(today.Sub(start).Hours()/24)+1)
	for d := start; !d.After(today); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format("2006-01-02"))
	}
	return out, "full"
}

// statsSessCacheTTL 是 session 视图缓存新鲜期。2027-01-01 10s→60s：全库
// 聚合（125K model_usage / 167K tool_usage）冷算 1.4~6s，10s TTL 下几乎每
// 次打开页面都在过期边沿重算；配合下方 stale-while-revalidate（过期先返
// 旧值+后台刷新），60s 降低重算频率，数据最多滞后 ~TTL+一次刷新耗时。
// 包级 var（非 const）供测试临时调大/恢复，消除墙钟依赖。
var statsSessCacheTTL = 60 * time.Second

// cloneStatRows 深拷行切片及行内 Models/Notes 切片（防调用方原地写
// Models[0]/Notes[0] 污染缓存；Models 保持非 nil 契约）。
func cloneStatRows(rows []statRowJSON) []statRowJSON {
	out := make([]statRowJSON, len(rows))
	for i, r := range rows {
		if r.Models != nil {
			r.Models = append(make([]string, 0, len(r.Models)), r.Models...)
		}
		if r.Notes != nil {
			r.Notes = append(make([]statNoteJSON, 0, len(r.Notes)), r.Notes...)
		}
		out[i] = r
	}
	return out
}

// statsSessionRows 全库会话合并（同 id 跨日累计；v10 窗口=statsFullWindow，
// v9 前恒近 7 天），last_ts 降序全量返回（/sessions 合并表数据源）——v11 起
// 去 2000 行截断（有多少读多少），分段由 handler 层 limit/offset 切片。
// last_ts 取最近活跃日本地零点毫秒（排序键保持既有日粒度稳定不漂移；
// v15 first_ts 已带真 started_at 时刻，仅作日期列展示小字不作排序）。
// notes 从 anomalies 派生（问题/亮点，结构化非 LLM）。
// 批量聚合（DaySessionsBulk 单次全库扫描）后按 dates 旧→新顺序合并；
// 缓存策略（2027-01-01）：TTL 内直接复用；过期先返旧值副本并单飞触发后台
// 刷新（stale-while-revalidate——高负载下冷算 2~6s 不再阻塞页面）；无缓存
// （serve 刚起）时等待在飞计算（预热/其他首请求）并共享其结果与错误（同一
// 批等待者只算一次、只失败一次，不各自串行重算）；否则自己同步算并返真实
// 错误（首次错误不缓存）。返回始终是深拷贝，行内 Models 恒非 nil。
func (a *API) statsSessionRows() ([]statRowJSON, string, error) {
	a.statsSessMu.Lock()
	// ① 已有缓存：新鲜直接返回；过期先返旧值并触发后台刷新（单飞）。
	if !a.statsSessAt.IsZero() {
		if time.Since(a.statsSessAt) >= statsSessCacheTTL && a.statsSessFlight == nil {
			fl := &statsSessFlight{done: make(chan struct{})}
			a.statsSessFlight = fl
			go a.runStatsSessFlight(fl)
		}
		rows, window := cloneStatRows(a.statsSessRows), a.statsSessWindow
		a.statsSessMu.Unlock()
		return rows, window, nil
	}
	// ② 无缓存：已在飞（预热或并发首请求）→ 等同一个完成信号并共享结果/错误。
	if fl := a.statsSessFlight; fl != nil {
		a.statsSessMu.Unlock()
		<-fl.done
		if fl.err != nil {
			return nil, "", fl.err
		}
		return cloneStatRows(fl.rows), fl.window, nil
	}
	// ③ 无缓存且无在飞：自己同步算（登记 flight 供并发请求共享）。
	fl := &statsSessFlight{done: make(chan struct{})}
	a.statsSessFlight = fl
	a.statsSessMu.Unlock()
	a.runStatsSessFlight(fl)
	if fl.err != nil {
		return nil, "", fl.err
	}
	return cloneStatRows(fl.rows), fl.window, nil
}

// statsSessFlight 一次在飞的会话统计聚合（启动预热/无缓存首算/过期后台刷新
// 共用同一形态）：done 在结果落定（成功、失败或 panic 兜底）后关闭；成功时
// rows/window 同写入 API 缓存；失败时 err 供同一批等待者共享。
type statsSessFlight struct {
	done   chan struct{}
	rows   []statRowJSON
	window string
	err    error
}

// statsSessComputeFn 聚合计算间接层（测试注入计数/阻塞/失败/panic；生产恒
// 指向 computeStatsSessionRows）。
var statsSessComputeFn = func(a *API) ([]statRowJSON, string, error) {
	return a.computeStatsSessionRows()
}

// runStatsSessFlight 同步执行一次在飞聚合并落定结果（调用方同步进入或
// goroutine 进入均可）：panic 兜底归成 error（不带走 serve 进程）；成功写
// 缓存 rows/window/At；失败时已有旧缓存（SWR 刷新失败）保留旧值并把
// statsSessAt 后移（避免每请求重试），无缓存不写 At（首次失败不缓存，下次
// 请求重试）；最后清 flight 并关闭 done 唤醒全部等待者。
func (a *API) runStatsSessFlight(fl *statsSessFlight) {
	var rows []statRowJSON
	var window string
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("stats session 计算 panic: %v", r)
			}
		}()
		rows, window, err = statsSessComputeFn(a)
	}()
	a.statsSessMu.Lock()
	if err == nil {
		a.statsSessRows = rows
		a.statsSessWindow = window
		a.statsSessAt = time.Now()
	} else if !a.statsSessAt.IsZero() {
		a.statsSessAt = time.Now() // 刷新失败：保留旧缓存，避免每请求重试
		log.Printf("httpapi: 会话统计后台刷新失败（保留旧缓存）: %v", err)
	} else {
		log.Printf("httpapi: 会话统计计算失败（未缓存）: %v", err)
	}
	fl.rows, fl.window, fl.err = rows, window, err
	if a.statsSessFlight == fl {
		a.statsSessFlight = nil
	}
	close(fl.done)
	a.statsSessMu.Unlock()
}

// prewarmStatsSession serve 启动预热（WithStatsPrewarm）：无缓存且无在飞时
// 起一次与请求路径同形态的计算（早到请求等同一个 flight 复用其结果）；
// 已有缓存或在飞则直接返回。
func (a *API) prewarmStatsSession() {
	go func() {
		a.statsSessMu.Lock()
		if !a.statsSessAt.IsZero() || a.statsSessFlight != nil {
			a.statsSessMu.Unlock()
			return
		}
		fl := &statsSessFlight{done: make(chan struct{})}
		a.statsSessFlight = fl
		a.statsSessMu.Unlock()
		a.runStatsSessFlight(fl)
	}()
}

// computeStatsSessionRows 是无缓存的 session 视图聚合内核（单次 DaySessionsBulk）。
func (a *API) computeStatsSessionRows() ([]statRowJSON, string, error) {
	agg := map[string]*sessionAgg{}
	dates, window := a.statsFullWindow(time.Now())
	days, err := analyze.DaySessionsBulk(a.zcodeDB, dates)
	if err != nil {
		return nil, "", fmt.Errorf("stats session bulk: %w", err)
	}
	for _, date := range dates {
		for _, s := range days[date] {
			x := agg[s.SessionID]
			if x == nil {
				x = &sessionAgg{row: statRowJSON{Key: s.SessionID, Label: s.Title},
					modelUse: map[string]int64{}}
				x.row.FirstDate = date // statsWindow 旧→新迭代，首见即最早
				// v15 条7：首见日的该日首条请求时刻=窗口内最早时刻（真
				// started_at 毫秒，非日零点——DaySessions 逐日取数带真时刻）。
				x.row.FirstTS = s.StartedAt
				agg[s.SessionID] = x
			}
			x.row.Sessions++
			x.row.In += s.In
			x.row.Out += s.Out
			x.cacheRead += s.CacheRead
			x.row.Total += s.In + s.Out
			x.requests += s.Requests
			x.row.LastDate = date
			if !x.dirSet && s.Directory != "" {
				x.row.Directory = s.Directory
				x.dirSet = true
			}
			if s.Model != "" {
				x.modelUse[s.Model] += s.In + s.Out
			}
			for _, an := range s.Anomalies {
				switch an.Type {
				case analyze.AnomalyCtxOverDiscipline:
					x.over300k += an.Count
				case analyze.AnomalyCtxNearHardlimit:
					x.over900k += an.Count
				case analyze.AnomalyHighRetry:
					x.retries += an.Count
				case analyze.AnomalyToolErrors:
					x.errs += an.Count
				}
			}
		}
	}
	out := make([]statRowJSON, 0, len(agg))
	for _, x := range agg {
		row := x.row
		row.Requests = x.requests
		row.CacheRead = x.cacheRead
		row.Errors = x.errs
		if x.requests > 0 {
			row.ErrorRate = float64(x.errs) / float64(x.requests)
		}
		row.Models = x.modelsSorted()
		if ts, err := time.ParseInLocation("2006-01-02", row.LastDate, time.Local); err == nil {
			row.LastTS = ts.UnixMilli()
		}
		row.Notes = sessionNotes(x)
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastTS != out[j].LastTS {
			return out[i].LastTS > out[j].LastTS // 最近活跃在前
		}
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total // 同日活跃者消耗优先
		}
		return out[i].Key < out[j].Key
	})
	return out, window, nil
}

// modelsSorted 输出去重模型集合，按窗口内用量降序（并列字典序，确定性）。
// 恒非 nil（JSON 输出 [] 而非 null，对齐 mock 契约）。
func (x *sessionAgg) modelsSorted() []string {
	out := make([]string, 0, len(x.modelUse))
	for m := range x.modelUse {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if x.modelUse[out[i]] != x.modelUse[out[j]] {
			return x.modelUse[out[i]] > x.modelUse[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

// sessionNotes 派生会话行 notes（problem/win 两类，纯结构化规则）。
func sessionNotes(x *sessionAgg) []statNoteJSON {
	var notes []statNoteJSON
	if x.over300k > 0 {
		notes = append(notes, statNoteJSON{Type: "problem",
			Text: fmt.Sprintf("%d 次请求水位超 300K 纪律线", x.over300k)})
	}
	if x.over900k > 0 {
		notes = append(notes, statNoteJSON{Type: "problem",
			Text: fmt.Sprintf("%d 次逼近 1M 硬限", x.over900k)})
	}
	if x.retries > 0 {
		notes = append(notes, statNoteJSON{Type: "problem",
			Text: fmt.Sprintf("高重试 %d 次", x.retries)})
	}
	if x.errs > 0 {
		notes = append(notes, statNoteJSON{Type: "problem",
			Text: fmt.Sprintf("工具错误 %d 次", x.errs)})
	}
	if in := x.row.In; in > 0 && x.requests >= 10 {
		hit := float64(x.cacheRead) / float64(in)
		if hit >= 0.9 {
			notes = append(notes, statNoteJSON{Type: "win",
				Text: fmt.Sprintf("缓存命中率 %.1f%%，真实增量 %s", hit*100,
					formatTokens(x.row.In-x.cacheRead))})
		}
	}
	return notes
}

// statsDayRows 近 7 天逐日聚合（sessions/requests/in/out/cache_read/
// errors/error_rate + 简明 notes）；单次 DaySessionsBulk 批量聚合。
// 成本取舍：一次全量加载换单连接（避免逐日 7 次开关库/全表扫描）；day
// 视图无缓存（仅近 7 天、前端单次请求不分段，重算成本可接受）。
func (a *API) statsDayRows() ([]statRowJSON, error) {
	dates := statsWindow(time.Now(), statsDays)
	days, err := analyze.DaySessionsBulk(a.zcodeDB, dates)
	if err != nil {
		return nil, fmt.Errorf("stats day bulk: %w", err)
	}
	var out []statRowJSON
	for _, date := range dates {
		day := days[date]
		row := statRowJSON{Key: date, Label: date, Sessions: len(day)}
		for _, s := range day {
			row.Requests += s.Requests
			row.In += s.In
			row.Out += s.Out
			row.CacheRead += s.CacheRead
			row.Total += s.In + s.Out
			for _, an := range s.Anomalies {
				if an.Type == analyze.AnomalyToolErrors {
					row.Errors += an.Count
				}
			}
		}
		if row.Requests > 0 {
			row.ErrorRate = float64(row.Errors) / float64(row.Requests)
			if row.Errors == 0 {
				row.Notes = append(row.Notes, statNoteJSON{Type: "win", Text: "零错误"})
			} else {
				row.Notes = append(row.Notes, statNoteJSON{Type: "problem",
					Text: fmt.Sprintf("工具错误 %d 次", row.Errors)})
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// statsAllRows 全库单行（规模+缓存命中+水位纪律，全部 COUNT/SUM 单查）。
func (a *API) statsAllRows() ([]statRowJSON, error) {
	tot, err := analyze.LibraryTotals(a.zcodeDB)
	if err != nil {
		return nil, err
	}
	st, err := analyze.LibraryStats(a.zcodeDB)
	if err != nil {
		return nil, err
	}
	row := statRowJSON{
		Key: "all", Label: "全部会话（全时段）",
		Sessions: int(st.Sessions), Requests: int(st.Requests),
		In: tot.In, Out: tot.Out, CacheRead: tot.CacheRead,
		Total: tot.In + tot.Out, Errors: int(st.Errors),
	}
	if st.Requests > 0 {
		row.ErrorRate = float64(st.Errors) / float64(st.Requests)
	}
	if tot.In > 0 {
		hit := float64(tot.CacheRead) / float64(tot.In)
		row.Notes = append(row.Notes, statNoteJSON{Type: "win",
			Text: fmt.Sprintf("缓存命中率 %.1f%%，上下文复用健康", hit*100)})
	}
	if st.Over300K > 0 {
		row.Notes = append(row.Notes, statNoteJSON{Type: "problem",
			Text: fmt.Sprintf("%d 行请求 >300K 水位纪律线", st.Over300K)})
	}
	if st.Errors > 0 {
		row.Notes = append(row.Notes, statNoteJSON{Type: "problem",
			Text: fmt.Sprintf("工具错误 %d 次（error_rate %.2f%%）", st.Errors, row.ErrorRate*100)})
	}
	return []statRowJSON{row}, nil
}

// formatTokens 是 stats notes 内嵌数值的 K/M 换算（与前端 fmtTokens 同
// 契约：<1000 原样；一位小数去尾零——文本场景无需前端再格式化）。
func formatTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return trimZero(float64(n)/1e9) + "B"
	case n >= 1_000_000:
		return trimZero(float64(n)/1e6) + "M"
	case n >= 1_000:
		return trimZero(float64(n)/1e3) + "K"
	default:
		return strconv.FormatInt(n, 10)
	}
}

func trimZero(v float64) string {
	s := fmt.Sprintf("%.1f", v)
	return strings.TrimSuffix(s, ".0")
}
