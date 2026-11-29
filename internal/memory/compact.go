// compact.go：MEMORY.md 索引确定性压缩（zb memory compact，2026-11-28 记忆治理 B）。
//
// 背景：ZCode 客户端把项目 MEMORY.md 全文注入且硬顶 25,000 字符/200 行，超限
// 尾部静默截断；写者只有模型自己（Write/Edit）。压缩必须是确定性文件变换，
// 不引模型、不依赖客户端内部、不删同目录单条记忆文件。
//
// 规则（按序执行，全部确定性）：
//  1. 去重：同一 file.md 出现多次 → 只留最后一条（删除更早的，保留原位置）。
//  2. 失效：**只认标题内的显式退役括注**（（已退役/（已废弃/（已删除/（已失效/
//     （已被…取代，或标题以这些词开头）→ 换成一行 `- ~~标题~~（已退役，见 [file](file)）`。
//     正文/hook 提到「已删除」但条目仍有效是常见形态，不得整条退役。
//  3. 超长：Hook 字符数 > 700 → 原行全文追加进同目录 archived-index-<YYYYMMDD>.md，
//     索引留一行指针 `- [标题](file.md) — 详见 archived-index-<date>.md`。
//  4. 达标：输出仍超 target → 按行号从小到大（最旧优先）把非失效条目移归档，
//     直到达标或无可移（指针行/失效标记行不再移，避免自我重复归档）。
//  5. 解析不出来的行（标题/空行/归档节/畸形行）原样保留（fail-open）。
//
// 写盘：WriteAtomic = 同目录临时文件 + rename，rename 前把原文件复制成
// path+".bak-<ts>"（调用方只在 Changed 时调用，故备份也只在变更时产生）。
package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultTargetChars 压缩目标（字符）：客户端硬顶 25,000，留 1,000 余量。
	DefaultTargetChars = 24000
	// maxHookRunes 单条 Hook 字符上限，超出整条移归档。700 为实测校准值：
	// 真实索引 66 条中位数 215、>700 仅 3 条；旧值 200 会把 24 条有效摘要误归档。
	maxHookRunes = 700
)

// entryLineRe 只认规范索引行 `- [标题](file.md) — hook`；hook 可省略。
// 分隔符接受中文破折号/短横（真实文件用 —）。标题含 ] 等畸形形态不匹配 →
// 落入 others 原样保留（fail-open）。
var entryLineRe = regexp.MustCompile(`^- \[([^\]]+)\]\(([^)]+\.md)\)(?:[ \t]+[—–-][ \t]+(.*))?[ \t]*$`)

// retiredMarkRe 失效标记（只认标题内的显式退役括注，不做语义猜测——领域致命项 2；
// 2026-11-28 校准：旧版匹配 Title+Hook 会把「正文提到已删除」的有效条目误退役）。
var retiredMarkRe = regexp.MustCompile(`（已退役|（已废弃|（已删除|（已失效|（已被[^）]*取代|^已退役|^已废弃|^已删除|^已失效`)

// Entry 是一条规范索引行。Line 为 0 基行号（按 \n 切分、CRLF 归一后）。
type Entry struct {
	Line  int
	Title string
	File  string
	Hook  string
	Raw   string
}

// Report 是压缩前后对照与动作计数（--json 直出）。
type Report struct {
	Path              string   `json:"path,omitempty"`
	BeforeChars       int      `json:"before_chars"`
	AfterChars        int      `json:"after_chars"`
	BeforeLines       int      `json:"before_lines"`
	AfterLines        int      `json:"after_lines"`
	RemovedDuplicates int      `json:"removed_duplicates"`
	Retired           int      `json:"retired"`
	OverlongArchived  int      `json:"overlong_archived"`
	TailArchived      int      `json:"tail_archived"`
	Changed           bool     `json:"changed"`
	ArchiveName       string   `json:"archive_name,omitempty"`
	ArchiveLines      []string `json:"-"` // 待追加到归档文件的原始行（CLI 落盘用，不进 JSON）
}

// ParseIndex 解析索引：返回规范条目（带 0 基行号）与非条目行（标题/空行/
// 归档节等，原样）。CRLF 按 \n 归一后处理，不修改行内容。
func ParseIndex(content string) (entries []Entry, others []string) {
	lines := splitLines(content)
	entries = make([]Entry, 0, len(lines)/2)
	others = make([]string, 0, len(lines)/2)
	for i, ln := range lines {
		if e, ok := parseEntryLine(i, ln); ok {
			entries = append(entries, e)
		} else {
			others = append(others, ln)
		}
	}
	return entries, others
}

// Compact 对 content 应用规则 1~4，返回压缩后全文与报告；不触碰磁盘
// （归档内容经 Report.ArchiveLines 交调用方落盘）。targetChars<=0 时用默认目标。
//
// 返回的 out 在 Changed=false 时与 content 逐字节相等（幂等前提）。
func Compact(content string, targetChars int) (out string, rep Report, err error) {
	if targetChars <= 0 {
		targetChars = DefaultTargetChars
	}
	rep = Report{
		BeforeChars: utf8.RuneCountInString(content),
		BeforeLines: lineCount(content),
	}
	eol := eolOf(content)
	lines := splitLines(content)
	entries := make([]Entry, 0, len(lines)/2)
	for i, ln := range lines {
		if e, ok := parseEntryLine(i, ln); ok {
			entries = append(entries, e)
		}
	}

	const (
		actKeep = iota
		actDrop
		actRetire
		actArchive
	)
	actions := make([]int, len(entries))
	archiveLines := make([]string, 0, 2)
	// 归档名先定：规则 4 的「移归档是否严格变小」预判须用真实文件名
	// （空名会低估指针长度，导致小条目误判为可移）。
	archiveName := archiveFileName(time.Now())

	markArchived := func(i int) {
		actions[i] = actArchive
		archiveLines = append(archiveLines, entries[i].Raw)
	}

	// 规则 1：同 file.md 只留最后一条（entries 已按行号升序）。
	groups := make(map[string][]int, len(entries))
	for i, e := range entries {
		key := strings.ToLower(e.File)
		groups[key] = append(groups[key], i)
	}
	for _, idxs := range groups {
		for _, j := range idxs[:len(idxs)-1] {
			actions[j] = actDrop
			rep.RemovedDuplicates++
		}
	}

	// 规则 2：显式失效标记 → 一行标记（保留 file 链接）。
	for i, e := range entries {
		if actions[i] != actKeep {
			continue
		}
		if retiredMarkRe.MatchString(e.Title) {
			actions[i] = actRetire
			rep.Retired++
		}
	}

	// 规则 3：Hook 超长 → 整条进归档，索引留指针。
	for i, e := range entries {
		if actions[i] != actKeep || isArchivePointer(e.Hook) {
			continue
		}
		if utf8.RuneCountInString(e.Hook) > maxHookRunes {
			markArchived(i)
			rep.OverlongArchived++
		}
	}

	render := func() string {
		override := make([]string, len(lines))
		hasOverride := make([]bool, len(lines))
		skip := make([]bool, len(lines))
		for i, e := range entries {
			switch actions[i] {
			case actDrop:
				skip[e.Line] = true
			case actRetire:
				override[e.Line] = retiredLine(e)
				hasOverride[e.Line] = true
			case actArchive:
				override[e.Line] = pointerLine(e, archiveName)
				hasOverride[e.Line] = true
			}
		}
		var b strings.Builder
		b.Grow(len(content))
		first := true
		for idx, ln := range lines {
			if skip[idx] {
				continue
			}
			if !first {
				b.WriteString(eol)
			}
			first = false
			if hasOverride[idx] {
				b.WriteString(override[idx])
			} else {
				b.WriteString(ln)
			}
		}
		return b.String()
	}

	out = render()

	// 规则 4：仍超 target → 最旧（行号最小）的非失效条目移归档，直到达标。
	// 指针行不参与（否则重复归档）；若指针比原行还长（空 hook 等）也跳过，
	// 保证每轮严格变小、不会死循环。
	for utf8.RuneCountInString(out) > targetChars {
		cand := -1
		for i, e := range entries {
			if actions[i] != actKeep || isArchivePointer(e.Hook) {
				continue
			}
			if utf8.RuneCountInString(pointerLine(e, archiveName)) >= utf8.RuneCountInString(e.Raw) {
				continue
			}
			cand = i // entries 按行号升序，首个可移即最旧
			break
		}
		if cand < 0 {
			break
		}
		markArchived(cand)
		rep.TailArchived++
		out = render()
	}

	rep.AfterChars = utf8.RuneCountInString(out)
	rep.AfterLines = lineCount(out)
	if len(archiveLines) > 0 {
		rep.ArchiveName = archiveName
	}
	rep.ArchiveLines = archiveLines
	rep.Changed = out != content
	return out, rep, nil
}

// WriteAtomic 原子替换 path：原文件先复制为 path+".bak-<ts>"（存在时），
// 新内容写同目录临时文件并 rename 覆盖。调用方只在 Changed 时调用。
func WriteAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if old, err := os.ReadFile(path); err == nil {
		backup := path + ".bak-" + time.Now().Format("20060102-150405")
		if werr := os.WriteFile(backup, old, 0o644); werr != nil {
			return fmt.Errorf("写备份 %s: %w", backup, werr)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("读取原文件（备份前置）%s: %w", path, err)
	}

	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("建临时文件（%s）: %w", dir, err)
	}
	tmpName := tmp.Name()
	abort := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		abort()
		return fmt.Errorf("写临时文件 %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		abort()
		return fmt.Errorf("sync 临时文件 %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("关闭临时文件 %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

// AppendArchive 把 lines 追加到 dir/name。文件不存在/为空时先写一段头。
// 已存在的完全相同整行跳过（同一归档重跑不产生重复内容，幂等兜底）。
func AppendArchive(dir, name string, lines []string) error {
	if name == "" || len(lines) == 0 {
		return nil
	}
	path := filepath.Join(dir, name)
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取归档 %s: %w", path, err)
	}
	have := make(map[string]bool, len(lines))
	for _, ln := range strings.Split(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n") {
		have[ln] = true
	}
	var buf strings.Builder
	if strings.TrimSpace(string(existing)) == "" {
		buf.WriteString("# 归档索引 " + archiveDateLabel(name) + "（zb memory compact 自动归档）\n\n")
		buf.WriteString("> 由 zb memory compact 追加：原行全文照搬，按文件名直接读对应 .md。\n\n")
	}
	added := 0
	for _, ln := range lines {
		if have[ln] {
			continue
		}
		buf.WriteString(ln)
		buf.WriteByte('\n')
		added++
	}
	if added == 0 {
		return nil
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("打开归档 %s: %w", path, err)
	}
	if _, err := f.WriteString(buf.String()); err != nil {
		_ = f.Close()
		return fmt.Errorf("写归档 %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync 归档 %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭归档 %s: %w", path, err)
	}
	return nil
}

// parseEntryLine 解析单行；不匹配返回 ok=false。
func parseEntryLine(lineNo int, ln string) (Entry, bool) {
	m := entryLineRe.FindStringSubmatch(ln)
	if m == nil {
		return Entry{}, false
	}
	return Entry{
		Line:  lineNo,
		Title: m[1],
		File:  m[2],
		Hook:  strings.TrimSpace(m[3]),
		Raw:   ln,
	}, true
}

// retiredLine 失效条目的单行标记形态（保留 file 链接便于追溯）。
func retiredLine(e Entry) string {
	return fmt.Sprintf("- ~~%s~~（已退役，见 [%s](%s)）", e.Title, e.File, e.File)
}

// pointerLine 归档后的索引指针行。
func pointerLine(e Entry, archiveName string) string {
	return fmt.Sprintf("- [%s](%s) — 详见 %s", e.Title, e.File, archiveName)
}

// isArchivePointer 判断 Hook 是否已是归档指针（避免二次归档）。
func isArchivePointer(hook string) bool {
	return strings.HasPrefix(hook, "详见 archived-index-")
}

// archiveFileName 归档文件名（同日多次压缩共用一份，追加去重）。
func archiveFileName(t time.Time) string {
	return "archived-index-" + t.Format("20060102") + ".md"
}

// archiveDateLabel 从归档文件名还原人读日期（archived-index-20260101.md →
// 2026-01-01）；形态不符时原样返回后缀。
func archiveDateLabel(name string) string {
	base := strings.TrimSuffix(name, ".md")
	base = strings.TrimPrefix(base, "archived-index-")
	if len(base) == 8 {
		return base[:4] + "-" + base[4:6] + "-" + base[6:]
	}
	return base
}

// splitLines 按 \n 切分并归一 CRLF（行内不再含 \r）。
func splitLines(content string) []string {
	return strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
}

// eolOf 返回文件主导行尾：出现 CRLF 则沿用 CRLF（未变更时逐字节还原）。
func eolOf(content string) string {
	if strings.Contains(content, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

// lineCount 行数口径与 doctor memory-index 一致：\n 计数 + 末行无换行时 +1；
// 空内容 0 行。
func lineCount(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}
