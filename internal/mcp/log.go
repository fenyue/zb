package mcp

// log.go：日志切片（tail / grep / context / count / 字节 offset 增量）。
//
// 为什么存在：`tail -N file` 是 Bash 高频形态（7 天 3,392 次），大文件整读
// 进上下文既慢又撑爆窗口。本工具 tail 从文件尾按 64KiB 块反向读 O(tail)，
// grep 从字节 offset 起正向扫描并回 next_offset 供增量续读，读取量恒受
// max_bytes 约束，不整读大文件。
//
// 领域致命项（task/2026-12-01-zb执行面三工具.md）：
//  1. 只读不写盘；tail 反向块读，grep 逐行扫描 + 读取预算，不整读大文件
//  2. 输出硬上限：扫描/输出共用 max_bytes（缺省 4MiB、上限 32MiB），单行回传
//     再截 4KiB，任一触顶标 truncated
//  3. 正则编译失败返回参数错误（不 panic）
//  4. next_offset 恒落在完整行边界：被预算截断的半行不消费，下轮从该行起点
//     重读（不丢不重）；line_no 为文件绝对行号（offset>0 时从文件头统计前缀）

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	logDefaultTail     = 50
	logMaxTail         = 500
	logDefaultMaxBytes = 4 << 20  // 4 MiB
	logMaxBytes        = 32 << 20 // 32 MiB
	logMaxContext      = 5
	logMaxMatches      = 500
	logBlockBytes      = 64 << 10 // 尾部反向读块
	logLineTextBytes   = 4 << 10  // 单行回传上限（防一行日志撑爆响应）
)

// logArgs / logMatch / logOutcome 是 log 工具的参数与返回结构。
type logArgs struct {
	File     string `json:"file"`
	Tail     int    `json:"tail"`
	Grep     string `json:"grep"`
	Context  int    `json:"context"`
	Count    bool   `json:"count"`
	Offset   int64  `json:"offset"`
	MaxBytes int    `json:"max_bytes"`
}

type logMatch struct {
	LineNo int      `json:"line_no"`
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

type logOutcome struct {
	File         string     `json:"file"`
	Size         int64      `json:"size"`
	TotalLines   int        `json:"total_lines"` // 全量扫描确认时的精确行数；未全量扫为 -1
	MatchedCount int        `json:"matched_count"`
	Matches      []logMatch `json:"matches"`
	Tail         []string   `json:"tail"`
	NextOffset   int64      `json:"next_offset"`
	Truncated    bool       `json:"truncated"`
}

// clampLogMaxBytes 归一 max_bytes：缺省 4MiB，上限 32MiB。
func clampLogMaxBytes(n int) int64 {
	return int64(clampMax(n, logDefaultMaxBytes, logMaxBytes))
}

func clampLogOffset(v, size int64) int64 {
	if v < 0 {
		return 0
	}
	if v > size {
		return size
	}
	return v
}

// handleLog 是 log 工具体。error 只用于参数/IO 失败（isError 通道）；截断
// 属正常结果，用 truncated 字段表达。
func (s *Server) handleLog(a logArgs) (logOutcome, error) {
	if strings.TrimSpace(a.File) == "" {
		return logOutcome{}, errors.New("file 必填（log 入参：file, tail?, grep?, context?, count?, offset?, max_bytes?）")
	}
	f, err := os.Open(a.File)
	if err != nil {
		return logOutcome{}, fmt.Errorf("打开日志文件失败: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return logOutcome{}, fmt.Errorf("stat 日志文件失败: %w", err)
	}
	if fi.IsDir() {
		return logOutcome{}, fmt.Errorf("不是普通文件（是目录）: %s", a.File)
	}
	size := fi.Size()
	budget := clampLogMaxBytes(a.MaxBytes)
	out := logOutcome{
		File:       a.File,
		Size:       size,
		Tail:       make([]string, 0),
		Matches:    make([]logMatch, 0),
		NextOffset: size,
		TotalLines: -1,
	}

	grep := strings.TrimSpace(a.Grep)
	switch {
	case grep == "" && !a.Count:
		// 尾读模式：只取文件尾，total_lines 仅当预算覆盖全文时精确。
		n := clampMax(a.Tail, logDefaultTail, logMaxTail)
		lines, total, truncated, err := tailLogLines(f, size, n, budget)
		if err != nil {
			return out, err
		}
		out.Tail = lines
		out.TotalLines = total
		out.Truncated = truncated
		out.NextOffset = size
		return out, nil

	case grep == "" && a.Count:
		// 无 grep 的 count：统计扫描窗口行数，不返回文本。
		start, err := alignLineStart(f, clampLogOffset(a.Offset, size), size)
		if err != nil {
			return out, err
		}
		res, err := scanGrep(f, size, start, budget, nil, 0, true)
		if err != nil {
			return out, err
		}
		out.MatchedCount = res.lines
		out.NextOffset = res.nextOffset
		out.Truncated = res.truncated
		if start == 0 && res.reachedEOF {
			out.TotalLines = res.lines
		}
		return out, nil

	default:
		re, err := regexp.Compile(grep)
		if err != nil {
			return logOutcome{}, fmt.Errorf("grep 正则编译失败: %w", err)
		}
		start, err := alignLineStart(f, clampLogOffset(a.Offset, size), size)
		if err != nil {
			return out, err
		}
		ctxN := clampMax(a.Context, 0, logMaxContext)
		res, err := scanGrep(f, size, start, budget, re, ctxN, a.Count)
		if err != nil {
			return out, err
		}
		out.MatchedCount = res.matched
		if !a.Count {
			out.Matches = res.matches
		}
		out.NextOffset = res.nextOffset
		out.Truncated = res.truncated
		if start == 0 && res.reachedEOF {
			out.TotalLines = res.lines
		}
		return out, nil
	}
}

// logScan 是正向扫描结果。matched=命中数（re=nil 时为扫描行数），lines=扫描
// 行数，nextOffset 恒为完整行边界。
type logScan struct {
	matches    []logMatch
	matched    int
	lines      int
	nextOffset int64
	reachedEOF bool
	truncated  bool
}

// countingReader 统计底层实际读取的字节数（含 bufio 预读）。
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// scanGrep 从 start 起正向扫描至多 budget 字节：逐行匹配 re（nil=只计行数），
// countOnly 时只计数不收集文本。被预算截断的半行不消费（next_offset 回退到
// 该行起点）；单行文本回传截 logLineTextBytes；输出累计超预算即停并标 truncated。
func scanGrep(f *os.File, size, start, budget int64, re *regexp.Regexp, ctxN int, countOnly bool) (logScan, error) {
	res := logScan{matches: make([]logMatch, 0), nextOffset: start}
	if start >= size {
		res.reachedEOF = true
		return res, nil
	}
	window := budget
	if start+window > size {
		window = size - start
	}
	lastWindow := start+window >= size // 本窗口是否覆盖到文件尾

	baseLine := 1
	if start > 0 {
		n, err := countNewlines(f, start)
		if err != nil {
			return res, err
		}
		baseLine = int(n) + 1
	}

	cr := &countingReader{r: io.NewSectionReader(f, start, window)}
	br := bufio.NewReaderSize(cr, logBlockBytes)
	lineNo := baseLine
	var lineStart int64 // 当前行相对 start 的起点
	var before []string
	type afterNeed struct{ idx, remain int }
	var pending []afterNeed
	outBytes := 0
	for {
		raw, rerr := br.ReadBytes('\n')
		processed := cr.n - int64(br.Buffered())
		if len(raw) == 0 {
			res.reachedEOF = processed >= window && lastWindow
			if processed >= window && !lastWindow {
				res.truncated = true
			}
			res.nextOffset = start + processed
			break
		}
		complete := raw[len(raw)-1] == '\n'
		if !complete && !(processed >= window && lastWindow) {
			// 被预算截断的半行：不消费，下轮从该行起点重读。
			res.nextOffset = start + lineStart
			res.truncated = true
			break
		}
		text := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		disp := clipLine(text, logLineTextBytes)
		res.lines++

		// 前序命中的 after 上下文：本行先补给它们。
		if len(pending) > 0 {
			live := pending[:0]
			for _, p := range pending {
				if p.remain > 0 {
					res.matches[p.idx].After = append(res.matches[p.idx].After, disp)
					outBytes += len(disp)
					p.remain--
				}
				if p.remain > 0 {
					live = append(live, p)
				}
			}
			pending = live
		}

		hit := re == nil || re.MatchString(text)
		if hit {
			res.matched++
			if !countOnly {
				if len(res.matches) >= logMaxMatches {
					res.truncated = true
				} else {
					m := logMatch{LineNo: lineNo, Text: disp}
					if len(before) > 0 {
						m.Before = append([]string(nil), before...)
					}
					res.matches = append(res.matches, m)
					outBytes += len(disp)
					if ctxN > 0 {
						pending = append(pending, afterNeed{idx: len(res.matches) - 1, remain: ctxN})
					}
				}
			}
		}
		if ctxN > 0 && !countOnly {
			if len(before) == ctxN {
				copy(before, before[1:])
				before = before[:ctxN-1]
			}
			before = append(before, disp)
		}
		lineNo++
		lineStart = processed
		if outBytes > int(budget) {
			res.truncated = true
			res.nextOffset = start + processed
			break
		}
		if rerr != nil {
			res.reachedEOF = processed >= window && lastWindow
			res.nextOffset = start + processed
			break
		}
	}
	return res, nil
}

// alignLineStart 防御性对齐：offset 落在行中时跳到下一行行首（next_offset
// 自身恒在行边界，此处只兜调用方手填 offset）。
func alignLineStart(f *os.File, start, size int64) (int64, error) {
	if start <= 0 || start >= size {
		return start, nil
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], start-1); err != nil {
		return start, err
	}
	if b[0] == '\n' {
		return start, nil
	}
	buf := make([]byte, 256<<10)
	pos := start
	for pos < size {
		n := int64(len(buf))
		if pos+n > size {
			n = size - pos
		}
		read, err := f.ReadAt(buf[:n], pos)
		if i := bytes.IndexByte(buf[:read], '\n'); i >= 0 {
			return pos + int64(i) + 1, nil
		}
		pos += int64(read)
		if err != nil {
			if err == io.EOF {
				break
			}
			return start, err
		}
	}
	return size, nil
}

// countNewlines 统计 [0, upto) 内的 '\n' 数（分块读，内存有界）。
func countNewlines(f *os.File, upto int64) (int64, error) {
	if upto <= 0 {
		return 0, nil
	}
	buf := make([]byte, 256<<10)
	var n, total int64
	for n < upto {
		chunk := int64(len(buf))
		if n+chunk > upto {
			chunk = upto - n
		}
		read, err := f.ReadAt(buf[:chunk], n)
		total += int64(bytes.Count(buf[:read], []byte{'\n'}))
		n += int64(read)
		if err != nil {
			if err == io.EOF {
				break
			}
			return 0, err
		}
	}
	return total, nil
}

// tailLogLines 取文件尾 maxLines 行：文件 ≤ budget 时全量读（total_lines 精确），
// 否则 64KiB 块反向读（total_lines 未知，返回 -1）。
func tailLogLines(f *os.File, size int64, maxLines int, budget int64) (lines []string, totalLines int, truncated bool, err error) {
	if size <= 0 {
		return []string{}, 0, false, nil
	}
	if size <= budget {
		buf := make([]byte, size)
		if _, err := f.ReadAt(buf, 0); err != nil && err != io.EOF {
			return nil, -1, false, err
		}
		all := splitLogLines(buf)
		total := len(all)
		if len(all) > maxLines {
			return all[len(all)-maxLines:], total, false, nil
		}
		return all, total, false, nil
	}
	rev, tr, err := tailLinesReverse(f, size, maxLines, budget)
	if err != nil {
		return nil, -1, false, err
	}
	return rev, -1, tr, nil
}

// tailLinesReverse 从文件尾按 64KiB 块反向读，取最后 maxLines 行（原序）。
// 末尾单个 '\n' 是行终止符，不计空行；行内 '\r' 剥离；单行截 4KiB。
// truncated 仅在字节预算不足以凑齐 maxLines 时置位（省略更早行是 tail 语义）。
func tailLinesReverse(f *os.File, size int64, maxLines int, maxBytes int64) ([]string, bool, error) {
	if size <= 0 || maxLines <= 0 {
		return []string{}, false, nil
	}
	eff := size
	var tailByte [1]byte
	if _, err := f.ReadAt(tailByte[:], size-1); err != nil {
		return nil, false, err
	}
	if tailByte[0] == '\n' {
		eff-- // 行终止符不产生空行
	}
	rev := make([]string, 0, maxLines) // 逆序：最后一行在前
	var pending []byte                 // 已读但未完整的「较新行」尾部
	pos := eff
	var read int64
	budgetHit := false
	for pos > 0 && len(rev) < maxLines {
		n := int64(logBlockBytes)
		if n > pos {
			n = pos
		}
		if read+n > maxBytes {
			n = maxBytes - read
			budgetHit = true
		}
		if n <= 0 {
			break
		}
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, pos-n); err != nil && err != io.EOF {
			return nil, false, err
		}
		pos -= n
		read += n
		data := make([]byte, 0, len(buf)+len(pending))
		data = append(data, buf...)
		data = append(data, pending...)
		parts := bytes.Split(data, []byte{'\n'})
		if pos > 0 {
			pending = append(pending[:0], parts[0]...) // 不完整首行留待下轮
			parts = parts[1:]
		} else {
			pending = nil
		}
		for i := len(parts) - 1; i >= 0 && len(rev) < maxLines; i-- {
			rev = append(rev, string(parts[i]))
		}
	}
	out := make([]string, 0, len(rev))
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, clipLine(strings.TrimSuffix(rev[i], "\r"), logLineTextBytes))
	}
	// 只报「预算不够凑齐 maxLines」：tail 省略更早行是工具语义本身，不算截断。
	return out, budgetHit && len(rev) < maxLines, nil
}

// splitLogLines 按 '\n' 切行：末尾单个 '\n' 是行终止符；'\r' 剥离；单行截 4KiB。
func splitLogLines(b []byte) []string {
	if len(b) == 0 {
		return []string{}
	}
	raw := bytes.Split(b, []byte{'\n'})
	if len(raw) > 1 && len(raw[len(raw)-1]) == 0 {
		raw = raw[:len(raw)-1]
	}
	out := make([]string, len(raw))
	for i, line := range raw {
		out[i] = clipLine(strings.TrimSuffix(string(line), "\r"), logLineTextBytes)
	}
	return out
}

// tailFileLines 是 tail 逻辑的文件路径入口（wait 命中后附尾部复用）。
func tailFileLines(path string, maxLines int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("不是普通文件（是目录）: %s", path)
	}
	lines, _, _, err := tailLogLines(f, fi.Size(), maxLines, int64(logDefaultMaxBytes))
	return lines, err
}

// clipLine 按字节截断并标省略号；切口退到 UTF-8 字符边界（不产生半个 rune）。
func clipLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
