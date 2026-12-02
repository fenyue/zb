package mcp

// wait.go：条件等待（替代 `sleep N` 轮询）。
//
// 为什么存在：7 天 Bash 审计里轮询等待占墙钟 30~33%（约 12h/周）——固定
// sleep + 手工检查是最大低效源。本工具把「等什么」声明化：命中立即返回
// （通常 <200ms），超时返回结构化 ok=false 状态（不是工具错误，调用方零
// 成本重试/放弃）。
//
// 领域致命项（task/2026-12-01-zb执行面三工具.md）：
//  1. 上限 590s（比 run_script 600s 留余量），超时返回 JSON 而非 isError
//  2. 无 goroutine/计时器泄漏：单循环 + time.Sleep，deadline 每轮重算
//  3. file-contains 只读文件尾 4MiB（限读防大文件整读），忽略大小写；
//     文件未变（size+mtime 相同）时复用上次结果，避免每 poll 重读
//  4. http 2xx/3xx=成功；process 用 os.FindProcess（Windows OpenProcess
//     失败即不存在，Unix 用 signal 0）

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	waitDefaultTimeoutMS = 120_000
	waitMaxTimeoutMS     = 590_000
	waitDefaultPollMS    = 200
	waitMaxPollMS        = 5_000
	waitMaxTailLines     = 200
	waitContainsWindow   = 4 << 20 // file-contains 只查文件尾 4MiB
	waitSnippetBytes     = 500
)

type waitArgs struct {
	Type      string `json:"type"`
	Path      string `json:"path"`
	Pattern   string `json:"pattern"`
	Address   string `json:"address"`
	PID       int    `json:"pid"`
	URL       string `json:"url"`
	TimeoutMS int    `json:"timeout_ms"`
	PollMS    int    `json:"poll_ms"`
	TailLines int    `json:"tail_lines"`
}

type waitOutcome struct {
	OK       bool     `json:"ok"`
	Type     string   `json:"type"`
	WaitedMS int64    `json:"waited_ms"`
	Matched  bool     `json:"matched"`
	Snippet  string   `json:"snippet,omitempty"`
	Tail     []string `json:"tail,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// normWaitMS 归一毫秒参数：≤0 回默认，超上限钳到上限（与 normTimeoutMS
// 同语义，界不同：wait 默认 120s/上限 590s）。
func normWaitMS(ms, def, max int) int {
	if ms <= 0 {
		return def
	}
	if ms > max {
		return max
	}
	return ms
}

// handleWait 是 wait 工具体：先校验参数造出检查闭包，再按 poll 间隔轮询到
// 命中或 deadline。参数错误也走结构化返回（ok=false + detail），不占 isError
// 通道——调用方统一按 JSON 字段决策。
func (s *Server) handleWait(a waitArgs) waitOutcome {
	start := time.Now()
	out := waitOutcome{Type: strings.TrimSpace(a.Type)}
	timeout := normWaitMS(a.TimeoutMS, waitDefaultTimeoutMS, waitMaxTimeoutMS)
	poll := normWaitMS(a.PollMS, waitDefaultPollMS, waitMaxPollMS)
	deadline := start.Add(time.Duration(timeout) * time.Millisecond)
	check, err := buildWaitCheck(a, time.Duration(poll)*time.Millisecond, deadline)
	if err != nil {
		out.Detail = err.Error()
		return out
	}

	last := ""
	first := true
	for {
		if !first {
			remain := time.Until(deadline)
			if remain <= 0 {
				break
			}
			if d := time.Duration(poll) * time.Millisecond; d < remain {
				time.Sleep(d)
			} else {
				time.Sleep(remain)
			}
			if time.Until(deadline) <= 0 {
				// 睡满窗口即收尾：不再探测一次（探测的超时收紧会覆盖掉
				// 「最后状态」的真实诊断信息）。
				break
			}
		}
		first = false
		matched, snippet, detail := check()
		last = detail
		if matched {
			out.OK, out.Matched = true, true
			out.Snippet, out.Detail = snippet, detail
			out.WaitedMS = time.Since(start).Milliseconds()
			if n := clampMax(a.TailLines, 0, waitMaxTailLines); n > 0 && strings.TrimSpace(a.Path) != "" {
				if tail, terr := tailFileLines(a.Path, n); terr == nil {
					out.Tail = tail
				} else {
					out.Detail += "；读尾部失败: " + terr.Error()
				}
			}
			return out
		}
	}
	out.WaitedMS = time.Since(start).Milliseconds()
	out.Detail = "超时未命中（最后状态: " + last + "）"
	return out
}

// buildWaitCheck 按 type 造检查闭包；参数缺失/非法返回错误（handleWait 转成
// 结构化 ok=false）。闭包捕获的缓存只在单次调用内使用，无包级可变状态。
// 单次探测（port/http）的超时按剩余窗口收紧，保证总耗时不超过 deadline。
func buildWaitCheck(a waitArgs, poll time.Duration, deadline time.Time) (func() (bool, string, string), error) {
	switch strings.TrimSpace(a.Type) {
	case "file-exists":
		path := strings.TrimSpace(a.Path)
		if path == "" {
			return nil, errors.New("file-exists 需 path")
		}
		return func() (bool, string, string) {
			fi, err := os.Stat(path)
			if err != nil {
				return false, "", "文件不存在或不可读: " + clipLine(err.Error(), 160)
			}
			return true, "", fmt.Sprintf("已存在（%d 字节）: %s", fi.Size(), path)
		}, nil

	case "file-contains":
		path := strings.TrimSpace(a.Path)
		if path == "" {
			return nil, errors.New("file-contains 需 path")
		}
		if a.Pattern == "" {
			return nil, errors.New("file-contains 需 pattern（子串，忽略大小写）")
		}
		needle := []byte(a.Pattern)
		var cached bool
		var cSize int64
		var cMod time.Time
		var cFound bool
		var cSnip string
		return func() (bool, string, string) {
			fi, err := os.Stat(path)
			if err != nil {
				cached = false
				return false, "", "文件不存在或不可读: " + clipLine(err.Error(), 160)
			}
			if cached && fi.Size() == cSize && fi.ModTime().Equal(cMod) {
				return cFound, cSnip, "文件未变，沿用上次结果"
			}
			buf, err := readFileTail(path, fi.Size(), waitContainsWindow)
			if err != nil {
				return false, "", "读取失败: " + clipLine(err.Error(), 160)
			}
			idx, found := containsFold(buf, needle)
			cached, cSize, cMod = true, fi.Size(), fi.ModTime()
			cFound, cSnip = found, ""
			if found {
				cSnip = snippetAround(buf, idx, len(needle))
				return true, cSnip, fmt.Sprintf("命中（文件 %d 字节）", fi.Size())
			}
			return false, "", fmt.Sprintf("未命中（文件 %d 字节）", fi.Size())
		}, nil

	case "file-changed":
		path := strings.TrimSpace(a.Path)
		if path == "" {
			return nil, errors.New("file-changed 需 path")
		}
		snap := func() waitFileState {
			fi, err := os.Stat(path)
			if err != nil {
				return waitFileState{}
			}
			return waitFileState{exists: true, size: fi.Size(), mod: fi.ModTime()}
		}
		base := snap()
		changed := func(cur waitFileState) bool {
			if cur.exists != base.exists || cur.size != base.size {
				return true
			}
			return !cur.mod.Equal(base.mod)
		}
		return func() (bool, string, string) {
			cur := snap()
			if changed(cur) {
				return true, "", "已变化（" + describeFileState(base) + " → " + describeFileState(cur) + "）"
			}
			return false, "", "未变化（" + describeFileState(cur) + "）"
		}, nil

	case "port":
		addr := strings.TrimSpace(a.Address)
		if addr == "" {
			return nil, errors.New("port 需 address（host:port）")
		}
		return func() (bool, string, string) {
			timeout := 500 * time.Millisecond
			if remain := time.Until(deadline); remain < timeout {
				timeout = remain
			}
			if timeout <= 0 {
				return false, "", "等待窗口已耗尽"
			}
			conn, err := net.DialTimeout("tcp", addr, timeout)
			if err != nil {
				return false, "", "连接失败: " + clipLine(err.Error(), 160)
			}
			_ = conn.Close()
			return true, "", "TCP 连接成功（" + addr + "）"
		}, nil

	case "process":
		if a.PID <= 0 {
			return nil, errors.New("process 需 pid（正整数）")
		}
		pid := a.PID
		return func() (bool, string, string) {
			if processAlive(pid) {
				return true, "", fmt.Sprintf("进程 %d 存活", pid)
			}
			return false, "", fmt.Sprintf("进程 %d 不存在", pid)
		}, nil

	case "http":
		u := strings.TrimSpace(a.URL)
		if u == "" {
			return nil, errors.New("http 需 url")
		}
		return func() (bool, string, string) {
			try := httpTryTimeout(poll)
			if remain := time.Until(deadline); remain < try {
				try = remain
			}
			if try <= 0 {
				return false, "", "等待窗口已耗尽"
			}
			client := &http.Client{Timeout: try}
			resp, err := client.Get(u)
			if err != nil {
				return false, "", "请求失败: " + clipLine(err.Error(), 160)
			}
			// 排空少量 body 后关闭（连接复用；不读全量防大响应占内存）
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			status := fmt.Sprintf("HTTP %d", resp.StatusCode)
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return true, "", status
			}
			return false, "", status
		}, nil

	default:
		return nil, fmt.Errorf("type 仅支持 file-exists / file-contains / file-changed / port / process / http（收到 %q）",
			a.Type)
	}
}

// httpTryTimeout：单次 http 尝试上限随 poll 缩放（1s~10s）——服务挂死时
// 不会因单次请求吃掉整个等待窗口。
func httpTryTimeout(poll time.Duration) time.Duration {
	d := 5 * poll
	if d < time.Second {
		d = time.Second
	}
	if d > 10*time.Second {
		d = 10 * time.Second
	}
	return d
}

// processAlive 判定 pid 是否存活：Windows 上 os.FindProcess 内部 OpenProcess
// 失败即不存在（Signal(0) 不支持，天然返回存活）；Unix 用 signal 0 探测，
// EPERM（进程属于他人）同样算存活。
func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

// readFileTail 读文件尾至多 max 字节；起点非文件头时丢弃首个不完整行。
func readFileTail(path string, size, max int64) ([]byte, error) {
	if size <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	start := size - max
	if start < 0 {
		start = 0
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return nil, err
	}
	if start > 0 {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		} else {
			buf = nil // 整个窗口是一行超长行：无法判定完整行，按未命中处理
		}
	}
	return buf, nil
}

// containsFold 忽略大小写的子串查找：先原样（ASCII 快路径），miss 再双小写。
// 返回命中位置（原缓冲字节偏移）。
func containsFold(hay, needle []byte) (int, bool) {
	if len(needle) == 0 {
		return 0, false
	}
	if i := bytes.Index(hay, needle); i >= 0 {
		return i, true
	}
	if i := bytes.Index(bytes.ToLower(hay), bytes.ToLower(needle)); i >= 0 {
		return i, true
	}
	return 0, false
}

// snippetAround 取命中位置所在行（行内以命中点为中心截 500 字节）。
func snippetAround(buf []byte, idx, patLen int) string {
	start, end := idx, idx+patLen
	if end > len(buf) {
		end = len(buf)
	}
	lineStart := start
	for lineStart > 0 && buf[lineStart-1] != '\n' {
		lineStart--
	}
	lineEnd := end
	for lineEnd < len(buf) && buf[lineEnd] != '\n' {
		lineEnd++
	}
	line := strings.TrimSuffix(string(buf[lineStart:lineEnd]), "\r")
	pos := idx - lineStart
	if pos < 0 || pos > len(line) {
		pos = 0
	}
	return clipAround(line, pos, waitSnippetBytes)
}

// waitFileState 是 file-changed 的基线/当前快照（三元组可判变化）。
type waitFileState struct {
	exists bool
	size   int64
	mod    time.Time
}

// clipAround 截取以 pos 为中心的 n 字节窗口（两端标省略号，切口退到 rune 边界）。
func clipAround(s string, pos, n int) string {
	if len(s) <= n {
		return s
	}
	start := pos - n/2
	if start < 0 {
		start = 0
	}
	if start+n > len(s) {
		start = len(s) - n
	}
	for start > 0 && !utf8.RuneStart(s[start]) {
		start--
	}
	end := start + n
	for end < len(s) && !utf8.RuneStart(s[end]) {
		end++
	}
	out := s[start:end]
	if start > 0 {
		out = "…" + out
	}
	if end < len(s) {
		out += "…"
	}
	return out
}

func describeFileState(s waitFileState) string {
	if !s.exists {
		return "不存在"
	}
	return fmt.Sprintf("size=%d mtime=%s", s.size, s.mod.Format(time.RFC3339Nano))
}
