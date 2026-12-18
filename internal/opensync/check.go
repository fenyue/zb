package opensync

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zb/internal/guard"
)

const (
	// binaryProbeBytes 二进制探测窗口：前 8000 字节内含 NUL 字节视为二进制。
	binaryProbeBytes = 8000

	// Hit.Kind 取值（JSON/输出契约）。
	KindSecret  = "secret"
	KindWord    = "word"
	KindPattern = "pattern"

	// StagedSource 是暂存区版本命中的来源标注。
	StagedSource = "暂存区"
)

// Hit 单条命中：Path 为仓库相对路径（斜杠）、Line 为 1 基行号、
// Rule 为规则名（密钥规则名/词表词/pattern 的 why）、Snippet 为打码片段、
// Source 为空=工作区内容或 StagedSource=暂存区内容。
type Hit struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Kind    string `json:"kind"`
	Rule    string `json:"rule"`
	Snippet string `json:"snippet"`
	Source  string `json:"source,omitempty"`
}

// UncheckedFile 读取失败而未能检查的文件（路径与已脱敏的错误文本）。
type UncheckedFile struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// CheckResult 扫描结果（Check 的返回值）。Accepted 为按 accepted_hits 豁免
// 而未计入 Hits 的既有命中数（词表/配置模式）。
type CheckResult struct {
	FilesScanned       int
	Hits               []Hit
	Accepted           int
	BinarySkipped      int
	BinarySkippedFiles []string
	SubmoduleSkipped   int
	SymlinkSkipped     int
	Unchecked          []UncheckedFile

	// seenHits / seenAccepted 按「路径+行号+类别+规则+列区间+原文」去重：
	// 工作区与暂存区都扫时，两份版本里完全相同位置上的同一命中只报一次
	// （工作区优先），避免既有豁免计数与命中列表被重复内容翻倍。
	seenHits     map[string]bool
	seenAccepted map[string]bool

	// binarySkippedSeen 记录已计入 BinarySkippedFiles 的路径（同一文件工作区
	// 与暂存区都是二进制时只计一次）。
	binarySkippedSeen map[string]bool
}

// CheckReport 是 --json 输出结构（字段名冻结供脚本消费）。
type CheckReport struct {
	OK                 bool            `json:"ok"`
	FilesScanned       int             `json:"files_scanned"`
	Hits               []Hit           `json:"hits"`
	Accepted           int             `json:"accepted"`
	BinarySkipped      int             `json:"binary_skipped"`
	BinarySkippedFiles []string        `json:"binary_skipped_files"`
	SubmoduleSkipped   int             `json:"submodule_skipped"`
	SymlinkSkipped     int             `json:"symlink_skipped"`
	Unchecked          int             `json:"unchecked"`
	UncheckedFiles     []UncheckedFile `json:"unchecked_files,omitempty"`
}

// Report 把内部结果转换为输出报告（OK 仅在无命中且无未能检查文件时为真；
// 未能检查文件错误经统一脱敏）。
func (r *CheckResult) Report() *CheckReport {
	hits := r.Hits
	if hits == nil {
		hits = []Hit{}
	}
	binaryFiles := r.BinarySkippedFiles
	if binaryFiles == nil {
		binaryFiles = []string{}
	}
	rep := &CheckReport{
		OK:                 len(r.Hits) == 0 && len(r.Unchecked) == 0,
		FilesScanned:       r.FilesScanned,
		Hits:               hits,
		Accepted:           r.Accepted,
		BinarySkipped:      r.BinarySkipped,
		BinarySkippedFiles: binaryFiles,
		SubmoduleSkipped:   r.SubmoduleSkipped,
		SymlinkSkipped:     r.SymlinkSkipped,
		Unchecked:          len(r.Unchecked),
	}
	if len(r.Unchecked) > 0 {
		rep.UncheckedFiles = make([]UncheckedFile, 0, len(r.Unchecked))
		for _, u := range r.Unchecked {
			rep.UncheckedFiles = append(rep.UncheckedFiles, UncheckedFile{
				Path:  u.Path,
				Error: RedactSecrets(u.Error),
			})
		}
	}
	return rep
}

// SkippedSummary 人类可读的子模块/符号链接未扫摘要（两者都不算失败）。
func (r *CheckReport) SkippedSummary() string {
	return fmt.Sprintf("子模块未扫 %d，符号链接未扫 %d", r.SubmoduleSkipped, r.SymlinkSkipped)
}

// markBinarySkipped 记录一个二进制未扫文件（同一路径只计一次，保持排序
// 稳定：索引条目按路径有序遍历）。
func (r *CheckResult) markBinarySkipped(rel string) {
	if r.binarySkippedSeen == nil {
		r.binarySkippedSeen = make(map[string]bool)
	}
	if r.binarySkippedSeen[rel] {
		return
	}
	r.binarySkippedSeen[rel] = true
	r.BinarySkipped++
	r.BinarySkippedFiles = append(r.BinarySkippedFiles, rel)
}

// Check 扫描 cfg.OpenRepo 中 git ls-files -s 列出的全部条目的工作区当前
// 内容；工作区与暂存区内容不同的文件（git diff --name-only）额外读取暂存区
// blob（git cat-file blob）扫描并标注「暂存区」来源。子模块条目（mode
// 160000）记「子模块未扫」、符号链接记「符号链接未扫」，两者都不算失败；
// 工作区已删除或变成符号链接的条目仍按暂存区那份扫描；未合并冲突条目
// （stage 非 0）记未能检查（同一路径只记一次）；skip_paths 前缀下跳过；前
// 8000 字节含 NUL 的二进制文件记为二进制未扫（并列出文件名）；读取失败记为
// 未能检查不静默放行；git 输出被截断按错误返回。逐行按 CRLF/LF 切分给 1 基
// 行号，三类规则（密钥形态、词表、extra_patterns）共用同一行扫描；命中片段
// 全部经 MaskSnippet 打码。
func Check(ctx context.Context, cfg *Config) (*CheckResult, error) {
	if cfg == nil {
		return nil, fmt.Errorf("配置为空")
	}
	if len(cfg.words) == 0 {
		return nil, fmt.Errorf("配置未加载词表（没有词表就等于没检查）")
	}
	g := NewGit(cfg.OpenRepo)
	entries, err := g.LsFilesIndex(ctx)
	if err != nil {
		return nil, fmt.Errorf("列出开源仓索引条目: %w", err)
	}
	unstagedOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "-c", "core.quotepath=false", "diff", "--name-only", "-z")
	if err != nil {
		return nil, fmt.Errorf("比较工作区与暂存区: %w", err)
	}
	worktreeDiffers := make(map[string]bool)
	for _, p := range strings.Split(unstagedOut, "\x00") {
		if p == "" {
			continue
		}
		worktreeDiffers[filepath.ToSlash(p)] = true
	}
	res := &CheckResult{Hits: []Hit{}, BinarySkippedFiles: []string{}}
	conflictSeen := make(map[string]bool)
	for _, entry := range entries {
		rel := entry.Path
		if skippedByPath(rel, cfg.SkipPaths) {
			continue
		}
		if entry.Stage != "0" {
			// 未合并冲突条目：同一路径在索引里可能有多个 stage，只记一次，
			// 按未能检查处理（检查不通过）。
			if !conflictSeen[rel] {
				conflictSeen[rel] = true
				res.Unchecked = append(res.Unchecked, UncheckedFile{Path: rel, Error: "存在未合并的冲突条目"})
			}
			continue
		}
		if entry.Mode == "160000" {
			res.SubmoduleSkipped++
			continue // 子模块未扫：不算失败、不读其工作区
		}
		if entry.Mode == "120000" {
			res.SymlinkSkipped++
			continue // 符号链接未扫：不算失败
		}
		full := filepath.Join(cfg.OpenRepo, filepath.FromSlash(rel))
		info, lerr := os.Lstat(full)
		worktreeUsable := false
		forceStaged := false
		switch {
		case lerr != nil:
			if os.IsNotExist(lerr) {
				// 工作区已删除：不静默跳过，仍按暂存区那份扫描判定。
				forceStaged = true
			} else {
				res.Unchecked = append(res.Unchecked, UncheckedFile{Path: rel, Error: lerr.Error()})
				continue
			}
		case info.Mode()&os.ModeSymlink != 0:
			// 工作区路径变成符号链接（索引是普通文件）：符号链接未扫不算
			// 失败，但索引里的版本仍要按暂存区那份检查。
			res.SymlinkSkipped++
			forceStaged = true
		case info.IsDir():
			res.Unchecked = append(res.Unchecked, UncheckedFile{Path: rel, Error: "路径是目录，无法作为文件扫描"})
			continue
		case !info.Mode().IsRegular():
			res.Unchecked = append(res.Unchecked, UncheckedFile{Path: rel, Error: "非常规文件，无法作为文件扫描"})
			continue
		default:
			worktreeUsable = true
		}
		counted := false
		if worktreeUsable {
			data, rerr := os.ReadFile(full)
			if rerr != nil {
				res.Unchecked = append(res.Unchecked, UncheckedFile{Path: rel, Error: rerr.Error()})
			} else if isBinary(data) {
				res.markBinarySkipped(rel)
			} else {
				res.FilesScanned++
				counted = true
				for i, line := range splitLines(data) {
					scanLine(rel, i+1, "", line, isAcceptedLine(rel, line, cfg), cfg, res)
				}
			}
		}
		if !worktreeDiffers[rel] && !forceStaged {
			continue
		}
		staged, err := g.CatFileBlob(ctx, entry.Blob)
		if err != nil {
			res.Unchecked = append(res.Unchecked, UncheckedFile{Path: rel, Error: "读取暂存区内容失败: " + err.Error()})
			continue
		}
		if isBinary(staged) {
			res.markBinarySkipped(rel)
			continue
		}
		if !counted {
			res.FilesScanned++
		}
		for i, line := range splitLines(staged) {
			scanLine(rel, i+1, StagedSource, line, isAcceptedLine(rel, line, cfg), cfg, res)
		}
	}
	return res, nil
}

// isAcceptedLine 判定 rel 的这一行是否命中 accepted_hits 豁免（路径精确
// 相等且行内容匹配 pattern 正则）。
func isAcceptedLine(rel, line string, cfg *Config) bool {
	for _, a := range cfg.acceptedHits {
		if a.path == rel && a.re.MatchString(line) {
			return true
		}
	}
	return false
}

// appendHit 追加去重后的命中（同 key 只报首次=工作区优先）。
func (r *CheckResult) appendHit(key string, h Hit) {
	if r.seenHits == nil {
		r.seenHits = make(map[string]bool)
	}
	if r.seenHits[key] {
		return
	}
	r.seenHits[key] = true
	r.Hits = append(r.Hits, h)
}

// addAccepted 统计去重后的已接受命中数。
func (r *CheckResult) addAccepted(key string) {
	if r.seenAccepted == nil {
		r.seenAccepted = make(map[string]bool)
	}
	if r.seenAccepted[key] {
		return
	}
	r.seenAccepted[key] = true
	r.Accepted++
}

// scanLine 扫描单行文本的三类规则并把命中追加到 res。区间来自预编译正则
// 或 guard.FindSecretHits，调用前已校验边界（越界防御性跳过）。source 为
// 空=工作区或 StagedSource=暂存区。accepted 为真时仅豁免词表与配置模式
// 命中并计入 res.Accepted；密钥形态命中永不豁免。
func scanLine(rel string, lineno int, source, line string, accepted bool, cfg *Config, res *CheckResult) {
	hitKey := func(kind, rule string, start, end int, raw string) string {
		return fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%d\x00%d\x00%s",
			rel, lineno, kind, rule, start, end, raw)
	}
	for _, h := range guard.FindSecretHits(line) {
		if h.Start < 0 || h.End > len(line) || h.Start >= h.End {
			continue
		}
		raw := line[h.Start:h.End]
		res.appendHit(hitKey(KindSecret, h.Rule, h.Start, h.End, raw), Hit{
			Path:    rel,
			Line:    lineno,
			Kind:    KindSecret,
			Rule:    h.Rule,
			Snippet: MaskSnippet(raw),
			Source:  source,
		})
	}
	for _, w := range cfg.words {
		for _, loc := range w.FindAllIndex(line) {
			if loc[0] < 0 || loc[1] > len(line) || loc[0] >= loc[1] {
				continue
			}
			raw := line[loc[0]:loc[1]]
			if accepted {
				res.addAccepted(hitKey(KindWord, w.Display, loc[0], loc[1], raw))
				continue
			}
			res.appendHit(hitKey(KindWord, w.Display, loc[0], loc[1], raw), Hit{
				Path:    rel,
				Line:    lineno,
				Kind:    KindWord,
				Rule:    w.Display,
				Snippet: MaskSnippet(raw),
				Source:  source,
			})
		}
	}
	for _, p := range cfg.compiledPatterns {
		for _, loc := range p.re.FindAllStringIndex(line, -1) {
			if loc[0] < 0 || loc[1] > len(line) || loc[0] >= loc[1] {
				continue
			}
			raw := line[loc[0]:loc[1]]
			if accepted {
				res.addAccepted(hitKey(KindPattern, p.rule, loc[0], loc[1], raw))
				continue
			}
			res.appendHit(hitKey(KindPattern, p.rule, loc[0], loc[1], raw), Hit{
				Path:    rel,
				Line:    lineno,
				Kind:    KindPattern,
				Rule:    p.rule,
				Snippet: MaskSnippet(raw),
				Source:  source,
			})
		}
	}
}

// isBinary 报告 data 前 binaryProbeBytes 字节内是否含 NUL 字节。
func isBinary(data []byte) bool {
	probe := data
	if len(probe) > binaryProbeBytes {
		probe = probe[:binaryProbeBytes]
	}
	return bytes.IndexByte(probe, 0) >= 0
}

// splitLines 按字节切行：CRLF 与 LF 都给对行号（行尾 \r 去掉），空文件
// 0 行，末尾换行不额外产生空行。
func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{'\n'})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	lines := make([]string, len(parts))
	for i, p := range parts {
		p = bytes.TrimSuffix(p, []byte{'\r'})
		lines[i] = string(p)
	}
	return lines
}
