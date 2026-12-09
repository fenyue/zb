package mcpbridge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// redacted 是脱敏后的统一替换文本。
const redacted = "<redacted>"

// queryValueRe 匹配 URL 查询串形态的「?k=v」/「&k=v」，只替换 v。
// 上游错误文本常带完整 URL，查询值未必都进了 secrets（如重定向后的键），
// 由形态兜底，保证密钥不随 URL 进日志。
var queryValueRe = regexp.MustCompile(`([?&][^=&\s"'#]+=)([^&\s"'#]*)`)

// SecretsFrom 汇总需要脱敏的明文：所有 header 值 + URL 查询参数值。
// 空值不收集（空串会命中任意位置）；按长度降序返回，保证长密钥先被整体替换，
// 避免短密钥先替换后把长密钥切碎、留下可辨认的残片。
func SecretsFrom(rawURL string, headers map[string]string) []string {
	seen := make(map[string]bool, len(headers)+4)
	out := make([]string, 0, len(headers)+4)
	add := func(v string) {
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	for _, v := range headers {
		add(v)
	}
	// URL userinfo（https://user:pass@host/…）同样是凭据：用户名与密码都并入
	// 脱敏表，错误文本里出现的完整 userinfo 形态按整段值替换。
	if u, err := url.Parse(rawURL); err == nil && u.User != nil {
		add(u.User.Username())
		if pass, ok := u.User.Password(); ok {
			add(pass)
		}
		add(u.User.String())
	}
	for _, v := range urlQueryValues(rawURL) {
		add(v)
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// urlQueryValues 尽力解析 URL 查询参数值；URL 本身不合法时仍尝试 '?' 之后的部分，
// 不能因为格式异常放弃脱敏（fail-safe 方向必须是多脱敏而不是少脱敏）。
func urlQueryValues(rawURL string) []string {
	var rawQuery string
	if u, err := url.Parse(rawURL); err == nil && u.RawQuery != "" {
		rawQuery = u.RawQuery
	} else if i := strings.IndexByte(rawURL, '?'); i >= 0 {
		rawQuery = rawURL[i+1:]
	}
	if rawQuery == "" {
		return nil
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil
	}
	var out []string
	for _, vs := range vals {
		out = append(out, vs...)
	}
	return out
}

// Scrub 把 secrets 中的值替换为 <redacted>，并把 URL 查询串形态 k=v 的 v 一并替换。
// 只做文本替换、不改变其它结构；secrets 含空串时跳过（空串替换会命中任意位置）。
func Scrub(s string, secrets []string) string {
	if s == "" {
		return s
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		s = strings.ReplaceAll(s, secret, redacted)
	}
	return queryValueRe.ReplaceAllString(s, "${1}"+redacted)
}

// attemptRecord 是 retry.jsonl 的一行；字段名是外部契约，勿随意改名。
type attemptRecord struct {
	TS        string `json:"ts"`
	Server    string `json:"server"`
	Method    string `json:"method"`
	Kind      string `json:"kind"`
	Attempt   int    `json:"attempt"`
	LimitMS   int64  `json:"limit_ms"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Phase     string `json:"phase"`
	Status    int    `json:"status"`
	Error     string `json:"error"`
}

// Logger 把重试留痕写 stderr 并追加到 JSONL 文件；所有输出先过 Scrub。
// 文件写失败不得影响桥接主流程：只提示一次，绝不 panic。并发安全（Attempt
// 可能同时被多个在飞请求调用）。
type Logger struct {
	mu              sync.Mutex
	errw            io.Writer
	file            string
	server          string
	secrets         []string
	fileErrReported bool
}

// NewLogger 构造留痕器。errw 为 nil 时丢弃 stderr 输出（测试便利）；
// file 可为空，表示只写 stderr。
func NewLogger(errw io.Writer, file, server string, secrets []string) *Logger {
	if errw == nil {
		errw = io.Discard
	}
	return &Logger{
		errw:    errw,
		file:    file,
		server:  server,
		secrets: append([]string(nil), secrets...),
	}
}

// Attempt 记录一次尝试：stderr 一行；只有失败/重试才追加到 JSONL 文件。
// 成功的 tools/call 每次一行的磁盘往返既无诊断价值又会让文件无限增长，
// 因此成功记录只留 stderr（ZCode 侧可收集），不改文件。
func (l *Logger) Attempt(method string, kind Kind, a AttemptInfo) {
	if l == nil {
		return
	}
	rec := attemptRecord{
		TS:        time.Now().UTC().Format(time.RFC3339Nano),
		Server:    Scrub(l.server, l.secrets),
		Method:    Scrub(method, l.secrets),
		Kind:      kind.String(),
		Attempt:   a.Attempt,
		LimitMS:   a.Limit.Milliseconds(),
		ElapsedMS: a.Elapsed.Milliseconds(),
		Phase:     a.Phase,
		Status:    a.Status,
	}
	if a.Err != nil {
		rec.Error = Scrub(a.Err.Error(), l.secrets)
	}
	line := fmt.Sprintf("zb-bridge %s %s kind=%s attempt=%d limit=%s elapsed=%s phase=%s status=%d",
		rec.Server, rec.Method, rec.Kind, rec.Attempt, a.Limit, a.Elapsed, rec.Phase, rec.Status)
	if rec.Error != "" {
		line += " error=" + rec.Error
	}
	if a.Err == nil {
		l.emit(line, nil) // 成功：只写 stderr，不落 JSONL（防每次调用一次磁盘往返）
		return
	}
	l.emit(line, &rec)
}

// Error 记录一条非尝试类错误（stderr 单行，不写 JSONL）。
func (l *Logger) Error(msg string) {
	if l == nil {
		return
	}
	l.emit("zb-bridge "+Scrub(msg, l.secrets), nil)
}

// emit 串行化 stderr 与文件写入；rec 非 nil 时追加 JSONL。
func (l *Logger) emit(line string, rec *attemptRecord) {
	line = singleLine(line)
	l.mu.Lock()
	defer l.mu.Unlock()
	writeStderr(l.errw, line+"\n")
	if rec == nil || l.file == "" {
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		l.reportFileErr(err)
		return
	}
	if err := appendJSONL(l.file, b); err != nil {
		l.reportFileErr(err)
	}
}

// reportFileErr 只在首次文件写失败时提示一次，避免刷屏；调用方须持有 l.mu。
func (l *Logger) reportFileErr(err error) {
	if l.fileErrReported {
		return
	}
	l.fileErrReported = true
	msg := "zb-bridge 留痕文件写入失败（后续同类错误不再提示）: " + singleLine(Scrub(err.Error(), l.secrets))
	writeStderr(l.errw, msg+"\n")
}

// writeStderr 尽力写 stderr。stderr 自身不可写时没有更外层的出口，唯一处置是
// 放弃本次写入；留痕失败不得影响桥接主流程，因此这里不返回错误。
func writeStderr(w io.Writer, s string) {
	if _, err := io.WriteString(w, s); err != nil {
		return
	}
}

// singleLine 压掉换行：stderr 必须单行，否则一条记录会被拆成多行。
func singleLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// appendJSONL 以追加方式写一行；父目录不存在则创建。
func appendJSONL(path string, line []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建留痕目录: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("打开留痕文件: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		if cerr := f.Close(); cerr != nil {
			return fmt.Errorf("写留痕文件: %v；关闭: %w", err, cerr)
		}
		return fmt.Errorf("写留痕文件: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("关闭留痕文件: %w", err)
	}
	return nil
}
