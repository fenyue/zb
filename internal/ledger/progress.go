package ledger

// 进度台账（2026-11-28，task/2026-11-28-zb进度台账db化.md）：
//   - 复用 events 表 kind=progress（幂等/备份/锁/时间线白拿），不建表不升 schema；
//   - 「当前状态」= 同 slug 的最新事件（seq 最大）；dedup_key 带纳秒后缀，
//     同 slug 多次 add 追加成流（events.dedup_key 唯一索引禁裸 slug 复用）；
//   - 证据门：done 必须有真实 git commit、--task 必须存在（含 task/archive/**
//     按 basename 归档形态）；claimed 必须带 summary（无法机验的声明不得混入
//     done）；doing/blocked 无证据要求；
//   - 读路径只读短开（注入/列表绝不建库），写路径走既有 writeTx 单事务单入口；
//   - 表格/标记块渲染为纯函数：inject 注入与 AGENTS.md sync 共用同一出口。

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// 进度状态四档（claimed=无法机验的声明，渲染恒标未验证）。
const (
	ProgressDoing   = "doing"
	ProgressDone    = "done"
	ProgressBlocked = "blocked"
	ProgressClaimed = "claimed"
)

const (
	// ProgressRenderMax 注入/sync 标记块渲染上限（只取最新 N 条）。
	ProgressRenderMax = 8
	// ProgressSummaryMax summary 字节上限（超限 UTF-8 安全截断并提示）。
	ProgressSummaryMax = 1024
	// progressPayloadMax payload 总字节上限（对齐 checkpoint 4K 契约）。
	progressPayloadMax = 4096
	// progressSlugMax slug 字节上限（防超长 dedup 键/payload）。
	progressSlugMax = 64

	// ProgressBeginMarker / ProgressEndMarker AGENTS.md 标记块边界注释。
	ProgressBeginMarker = "<!-- zb-progress:begin -->"
	ProgressEndMarker   = "<!-- zb-progress:end -->"
)

// progressStatuses 合法状态枚举（校验单一来源）。
var progressStatuses = []string{ProgressDoing, ProgressDone, ProgressBlocked, ProgressClaimed}

// IsProgressStatus 报告状态是否为合法四档之一（CLI 过滤参数校验用）。
func IsProgressStatus(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, st := range progressStatuses {
		if s == st {
			return true
		}
	}
	return false
}

// progressCommitRe commit 形态（4~40 位十六进制，git 缩写下限 4）。
var progressCommitRe = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)

// ProgressEntry 进度条目（读路径 JSON 形态=CLI --json 契约）。
type ProgressEntry struct {
	Seq       int64  `json:"seq"`
	Slug      string `json:"slug"`
	Status    string `json:"status"`
	Date      string `json:"date"`
	Summary   string `json:"summary"`
	Commit    string `json:"commit"`
	Task      string `json:"task"`
	ProofKind string `json:"proof_kind"`
	Ts        string `json:"ts,omitempty"`
}

// progressPayload payload 线格式（v=1 当前版；读端 v==0 兼容早期缺省）。
type progressPayload struct {
	V         int    `json:"v"`
	Slug      string `json:"slug"`
	Status    string `json:"status"`
	Date      string `json:"date"`
	Summary   string `json:"summary"`
	Commit    string `json:"commit"`
	Task      string `json:"task"`
	ProofKind string `json:"proof_kind"`
}

// ProgressFilter 读过滤（空=全部；Limit<=0=不限）。
type ProgressFilter struct {
	Slug   string
	Status string
	Limit  int
}

// ProgressAddResult 写入结果（Entry=归一后条目，便于 CLI 回显）。
type ProgressAddResult struct {
	Entry     ProgressEntry
	Seq       int64
	Truncated bool // summary 超长被截断
}

// NormalizeProgress 归一与语义校验：状态枚举、slug 缺省生成/形态、日期定形、
// summary 截断、done/claimed 的证据前置条件。返回截断标记。
func NormalizeProgress(e ProgressEntry, today time.Time) (ProgressEntry, bool, error) {
	e.Status = strings.ToLower(strings.TrimSpace(e.Status))
	valid := false
	for _, st := range progressStatuses {
		if e.Status == st {
			valid = true
			break
		}
	}
	if !valid {
		return e, false, fmt.Errorf("%w: --status %q 非法（doing|done|blocked|claimed）", os.ErrInvalid, e.Status)
	}
	e.Slug = strings.TrimSpace(e.Slug)
	e.Commit = strings.TrimSpace(e.Commit)
	e.Task = filepath.ToSlash(strings.TrimSpace(e.Task))
	e.Summary = strings.TrimSpace(e.Summary)
	if e.Slug == "" {
		e.Slug = slugFromTask(e.Task)
	}
	if e.Slug == "" {
		e.Slug = slugFromText(e.Summary)
	}
	if e.Slug == "" {
		return e, false, fmt.Errorf("%w: 无法确定 slug（给 --slug，或用 --task/--summary 生成）", os.ErrInvalid)
	}
	if err := validateProgressSlug(e.Slug); err != nil {
		return e, false, err
	}
	if e.Date == "" {
		e.Date = today.Local().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", e.Date); err != nil {
		return e, false, fmt.Errorf("%w: --date %q 须为 YYYY-MM-DD", os.ErrInvalid, e.Date)
	}
	summary, truncated := truncateProgressSummary(e.Summary, ProgressSummaryMax)
	e.Summary = summary
	switch e.Status {
	case ProgressDone:
		if e.Commit == "" {
			return e, truncated, fmt.Errorf("%w: done 必须提供 --commit（真实 git 提交号；台账拒绝口头完成）", os.ErrInvalid)
		}
		e.ProofKind = "commit"
	case ProgressClaimed:
		if e.Summary == "" {
			return e, truncated, fmt.Errorf("%w: claimed 必须提供 --summary（说明为何无法机验）", os.ErrInvalid)
		}
		e.ProofKind = "unverified"
	default:
		e.ProofKind = "none"
	}
	return e, truncated, nil
}

// ValidateProgressProof 机验证据：done 的 commit 必须是仓库内真实 commit；
// --task 提供的计划文件必须存在（绝对/相对项目根，或 task/archive/** 同
// basename 的归档形态）。校验失败返回 os.ErrInvalid 包裹（CLI exit 2）。
func ValidateProgressProof(root string, e ProgressEntry) error {
	root = strings.TrimSpace(root)
	if root == "" {
		return fmt.Errorf("%w: 项目根为空，无法校验证据", os.ErrInvalid)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("%w: 解析项目根 %s: %v", os.ErrInvalid, root, err)
	}
	if e.Status == ProgressDone {
		if err := checkCommitProof(abs, e.Commit); err != nil {
			return err
		}
	}
	if e.Task != "" {
		if err := checkTaskFile(abs, e.Task); err != nil {
			return err
		}
	}
	return nil
}

// checkCommitProof git cat-file -e <sha>^{commit}（-C 仓库根；非 git 目录回退
// root，由 git 自身失败报「不是真实 commit」）。
func checkCommitProof(root, sha string) error {
	if !progressCommitRe.MatchString(sha) {
		return fmt.Errorf("%w: --commit %q 不是真实 commit（须 4~40 位十六进制 SHA）", os.ErrInvalid, sha)
	}
	repo := root
	if out, err := exec.Command("git", "-C", root, "rev-parse", "--show-toplevel").Output(); err == nil {
		if top := strings.TrimSpace(string(out)); top != "" {
			repo = top
		}
	}
	cmd := exec.Command("git", "-C", repo, "cat-file", "-e", sha+"^{commit}")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("%w: --commit %q 不是真实 commit（git cat-file -e 失败: %s）", os.ErrInvalid, sha, detail)
	}
	return nil
}

// checkTaskFile 计划文件存在性：先按给定路径（相对项目根）判存，未命中再在
// task/archive/** 按 basename 找归档形态（integrate 30 天归档后旧引用仍有效）。
func checkTaskFile(root, task string) error {
	p := task
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, filepath.FromSlash(task))
	}
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return nil
	}
	base := filepath.Base(filepath.FromSlash(task))
	found := ""
	walkErr := filepath.WalkDir(filepath.Join(root, "task", "archive"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 单点不可读/目录缺失跳过（fail-soft，只影响本层判定）
		}
		if !d.IsDir() && d.Name() == base {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return fmt.Errorf("%w: 扫描 task/archive 失败: %v", os.ErrInvalid, walkErr)
	}
	if found != "" {
		return nil
	}
	return fmt.Errorf("%w: task 文件不存在: %s（task/archive/** 也没找到 %s）", os.ErrInvalid, task, base)
}

// AddProgressChecked 完整写入路径：归一 → 机验证据（git/task）→ 落 events。
// 任一步失败不写库（证据门不可绕过）。
func (s *Store) AddProgressChecked(root string, e ProgressEntry, sessionID string) (ProgressAddResult, error) {
	if strings.TrimSpace(root) == "" {
		root = s.root
	}
	norm, truncated, err := NormalizeProgress(e, time.Now())
	if err != nil {
		return ProgressAddResult{}, err
	}
	if err := ValidateProgressProof(root, norm); err != nil {
		return ProgressAddResult{}, err
	}
	seq, err := s.addProgress(norm, sessionID)
	if err != nil {
		return ProgressAddResult{}, err
	}
	norm.Seq = seq
	return ProgressAddResult{Entry: norm, Seq: seq, Truncated: truncated}, nil
}

// addProgress 单事务写 progress 事件（dedup_key 带纳秒后缀，同 slug 追加成流）。
func (s *Store) addProgress(e ProgressEntry, sessionID string) (int64, error) {
	payload, err := json.Marshal(progressPayload{
		V: 1, Slug: e.Slug, Status: e.Status, Date: e.Date,
		Summary: e.Summary, Commit: e.Commit, Task: e.Task, ProofKind: e.ProofKind,
	})
	if err != nil {
		return 0, fmt.Errorf("序列化 progress payload: %w", err)
	}
	if len(payload) > progressPayloadMax {
		return 0, fmt.Errorf("%w: progress payload %d B 超限 %d", os.ErrInvalid, len(payload), progressPayloadMax)
	}
	var seq int64
	err = s.writeTx(cliLockTimeout, sessionID, func(tx *sql.Tx) error {
		base := time.Now().UnixNano()
		for i := 0; i < 5; i++ {
			key := fmt.Sprintf("progress:%s:%d", e.Slug, base+int64(i))
			inserted, ierr := insertEventTx(tx, nowRFC3339(), "progress", e.Slug, sessionID,
				"cli", e.Commit, key, string(payload))
			if ierr != nil {
				return ierr
			}
			if !inserted {
				continue // 纳秒键撞车（极罕见）：顺延重试，绝不覆盖历史
			}
			return tx.QueryRow(`SELECT last_insert_rowid()`).Scan(&seq)
		}
		return fmt.Errorf("%w: progress 事件去重键连续冲突（5 次重试后放弃）", os.ErrInvalid)
	})
	return seq, err
}

// ListProgress 当前状态列表（同 slug 取最新事件；按日期/seq 倒序）。
func (s *Store) ListProgress(f ProgressFilter) ([]ProgressEntry, error) {
	return readProgress(s.db, f)
}

// GetProgress 单 slug 当前状态（查无返回 nil,nil）。
func (s *Store) GetProgress(slug string) (*ProgressEntry, error) {
	entries, err := readProgress(s.db, ProgressFilter{Slug: strings.TrimSpace(slug), Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return &entries[0], nil
}

// ReadProgressAt 只读短开读进度列表（inject 注入用；库不存在/坏库报错由调用
// 方 fail-open，绝不建库）。解析失败/未知 payload 版本的坏行保守跳过。
func ReadProgressAt(dbPath string, f ProgressFilter) ([]ProgressEntry, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return readProgress(db, f)
}

// readProgress 读+解析+同 slug 去重（最新 seq 胜）+过滤+排序。
func readProgress(db *sql.DB, f ProgressFilter) ([]ProgressEntry, error) {
	rows, err := db.Query(`SELECT seq,ts,payload FROM events WHERE kind='progress' ORDER BY seq DESC`)
	if err != nil {
		return nil, fmt.Errorf("读 progress 事件: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	out := []ProgressEntry{}
	for rows.Next() {
		var (
			seq int64
			ts  string
			raw string
		)
		if err := rows.Scan(&seq, &ts, &raw); err != nil {
			return nil, fmt.Errorf("扫描 progress 行: %w", err)
		}
		var p progressPayload
		if json.Unmarshal([]byte(raw), &p) != nil || (p.V != 0 && p.V != 1) {
			continue // 坏 payload/未知版本保守跳过（不炸不丢其它行）
		}
		slug := strings.TrimSpace(p.Slug)
		if slug == "" || seen[slug] {
			continue // seq 倒序扫描：首见即最新，后续同 slug 是历史
		}
		seen[slug] = true
		e := ProgressEntry{
			Seq: seq, Slug: slug, Status: p.Status, Date: p.Date,
			Summary: p.Summary, Commit: p.Commit, Task: p.Task,
			ProofKind: p.ProofKind, Ts: ts,
		}
		if e.Date == "" && len(ts) >= 10 {
			e.Date = ts[:10]
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 progress 行: %w", err)
	}
	if f.Status != "" {
		kept := out[:0]
		for _, e := range out {
			if e.Status == f.Status {
				kept = append(kept, e)
			}
		}
		out = kept
	}
	if f.Slug != "" {
		kept := out[:0]
		for _, e := range out {
			if e.Slug == f.Slug {
				kept = append(kept, e)
			}
		}
		out = kept
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date // YYYY-MM-DD 字典序=时间序
		}
		return out[i].Seq > out[j].Seq
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// ---- 渲染（inject 与 sync 共用纯函数）----

// RenderProgressTable markdown 表格（空列表返回 ""）：日期/任务/状态/证据/详情。
func RenderProgressTable(entries []ProgressEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("| 日期 | 任务 | 状态 | 证据 | 详情 |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, e := range entries {
		b.WriteString("| ")
		b.WriteString(progressDateCell(e.Date))
		b.WriteString(" | ")
		b.WriteString(progressTaskCell(e))
		b.WriteString(" | ")
		b.WriteString(progressStatusCell(e.Status))
		b.WriteString(" | ")
		b.WriteString(progressEvidenceCell(e))
		b.WriteString(" | ")
		b.WriteString(progressDetailCell(e.Task))
		b.WriteString(" |\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// RenderProgressBlock 注入段（标题+表格；空列表返回 ""=调用方零追加）。
func RenderProgressBlock(entries []ProgressEntry) string {
	table := RenderProgressTable(entries)
	if table == "" {
		return ""
	}
	return "# 进度台账（db 唯一事实源；台账无记录=未完成）\n\n" + table
}

// RenderProgressMarkerBlock AGENTS.md 标记块全文（幂等字节形态）。
func RenderProgressMarkerBlock(entries []ProgressEntry) string {
	var b strings.Builder
	b.WriteString(ProgressBeginMarker + "\n")
	b.WriteString("<!-- 由 zb progress sync 生成，勿手改；状态以台账 db 为准 -->\n")
	if table := RenderProgressTable(entries); table != "" {
		b.WriteString(table + "\n")
	} else {
		b.WriteString("（台账暂无记录）\n")
	}
	b.WriteString(ProgressEndMarker)
	return b.String()
}

// SyncProgressFile 把进度表同步进 file 的标记块（只替换标记之间内容；标记缺失
// 时插入「## 进度指针」节末尾的「历史批次」之前）。dryRun 只返回将写入的块，
// 不落盘。返回 changed=文件内容是否变化。
func SyncProgressFile(entries []ProgressEntry, file string, dryRun bool) (changed bool, block string, err error) {
	block = RenderProgressMarkerBlock(entries)
	data, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return false, block, fmt.Errorf("%w: 文件不存在: %s", os.ErrInvalid, file)
		}
		return false, block, fmt.Errorf("读取 %s: %w", file, err)
	}
	src := string(data)
	crlf := strings.Contains(src, "\r\n")
	lines := strings.Split(src, "\n")
	blockLines := strings.Split(block, "\n")
	if crlf {
		for i := range blockLines {
			blockLines[i] += "\r"
		}
	}

	begin, end := -1, -1
	for i, ln := range lines {
		switch strings.TrimSpace(ln) {
		case ProgressBeginMarker:
			if begin < 0 {
				begin = i
			}
		case ProgressEndMarker:
			if begin >= 0 && end < 0 {
				end = i
			}
		}
	}
	var out []string
	switch {
	case begin >= 0 && end >= 0 && end > begin:
		out = append(out, lines[:begin]...)
		out = append(out, blockLines...)
		out = append(out, lines[end+1:]...)
	case begin >= 0 || end >= 0:
		return false, block, fmt.Errorf("%w: 标记块不完整或顺序颠倒（begin=%d end=%d）", os.ErrInvalid, begin, end)
	default:
		heading := -1
		for i, ln := range lines {
			if strings.TrimSpace(ln) == "## 进度指针" {
				heading = i
				break
			}
		}
		if heading < 0 {
			return false, block, fmt.Errorf("%w: 未找到「## 进度指针」节，无法插入标记块", os.ErrInvalid)
		}
		sectionEnd := len(lines)
		for i := heading + 1; i < len(lines); i++ {
			t := strings.TrimSpace(lines[i])
			if strings.HasPrefix(t, "## ") || strings.HasPrefix(t, "# ") {
				sectionEnd = i
				break
			}
		}
		insertAt := sectionEnd
		for i := heading + 1; i < sectionEnd; i++ {
			if strings.HasPrefix(strings.TrimSpace(lines[i]), "历史批次") {
				insertAt = i
				break
			}
		}
		var insert []string
		if insertAt > 0 && strings.TrimSpace(lines[insertAt-1]) != "" {
			insert = append(insert, "")
		}
		insert = append(insert, blockLines...)
		if insertAt < len(lines) && strings.TrimSpace(lines[insertAt]) != "" {
			insert = append(insert, "")
		}
		out = append(out, lines[:insertAt]...)
		out = append(out, insert...)
		out = append(out, lines[insertAt:]...)
	}
	result := strings.Join(out, "\n")
	if strings.HasSuffix(src, "\n") && !strings.HasSuffix(result, "\n") {
		result += "\n"
	}
	changed = result != src
	if dryRun || !changed {
		return changed, block, nil
	}
	mode := os.FileMode(0o644)
	if fi, serr := os.Stat(file); serr == nil {
		mode = fi.Mode().Perm()
	}
	if werr := atomicWriteFile(file, []byte(result), mode); werr != nil {
		return false, block, fmt.Errorf("写入 %s: %w", file, werr)
	}
	return changed, block, nil
}

// ---- 辅助 ----

// truncateProgressSummary UTF-8 安全截断到 ≤max 字节（留「…」余量）。
func truncateProgressSummary(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.ToValidUTF8(s[:cut], "") + "…", true
}

// slugFromTask 由 task 路径 basename 生成 slug（去 .md，空白→-）。
func slugFromTask(task string) string {
	if task == "" {
		return ""
	}
	base := filepath.Base(filepath.FromSlash(task))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	return slugFromText(base)
}

// slugFromText 文本前 24 rune 转 kebab 形态（空白/标点收敛为 -）。
func slugFromText(s string) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > 24 {
		r = r[:24]
	}
	var b strings.Builder
	dash := false
	for _, c := range r {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c >= 0x4e00 && c <= 0x9fff, c == '_', c == '.':
			b.WriteRune(c)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// validateProgressSlug slug 形态守卫（非空、≤64B、无空白/冒号/换行）。
func validateProgressSlug(slug string) error {
	if len(slug) > progressSlugMax {
		return fmt.Errorf("%w: slug %q 超长（≤%d 字节）", os.ErrInvalid, slug, progressSlugMax)
	}
	for _, r := range slug {
		if r <= ' ' || r == ':' || r == '\n' || r == '\r' || r == '\t' {
			return fmt.Errorf("%w: slug %q 含空白/冒号等非法字符", os.ErrInvalid, slug)
		}
	}
	return nil
}

// progressStatusCell 状态列（claimed 恒标未验证，禁与 done 混淆）。
func progressStatusCell(status string) string {
	switch status {
	case ProgressDone:
		return "✅ done"
	case ProgressClaimed:
		return "⚠️未验证"
	case ProgressDoing:
		return "🔄 doing"
	case ProgressBlocked:
		return "⛔ blocked"
	}
	return mdProgressCell(status)
}

// progressDateCell 日期列（YYYY-MM-DD → MM-DD）。
func progressDateCell(date string) string {
	if len(date) >= 10 {
		return mdProgressCell(date[5:10])
	}
	if date == "" {
		return "-"
	}
	return mdProgressCell(date)
}

// progressTaskCell 任务列（summary 优先，缺省 slug；≤60 rune）。
func progressTaskCell(e ProgressEntry) string {
	text := strings.TrimSpace(e.Summary)
	if text == "" {
		text = e.Slug
	}
	if r := []rune(text); len(r) > 60 {
		text = string(r[:60]) + "…"
	}
	return mdProgressCell(text)
}

// progressEvidenceCell 证据列（done=commit short；claimed=未验证）。
func progressEvidenceCell(e ProgressEntry) string {
	switch e.Status {
	case ProgressDone:
		short := e.Commit
		if len(short) > 7 {
			short = short[:7]
		}
		return "commit " + mdProgressCell(short)
	case ProgressClaimed:
		return "未验证"
	}
	return "-"
}

// progressDetailCell 详情列（task 路径 markdown 链接；空=-）。
func progressDetailCell(task string) string {
	task = strings.TrimSpace(task)
	if task == "" {
		return "-"
	}
	if task == "" || strings.ContainsAny(task, " \t()[]|\n\r") {
		return mdProgressCell(task)
	}
	return "[" + task + "](" + task + ")"
}

// mdProgressCell 表格单元转义（竖线/换行破坏表格结构）。
func mdProgressCell(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "|", `\|`)
}
