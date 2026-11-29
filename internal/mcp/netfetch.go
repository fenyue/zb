package mcp

// netfetch.go：net_fetch——带「直连→本地梯子→国内镜像」回退链的结构化抓取。
//
// 为什么存在：WebFetch 实测近 30 天 77 失败（49 TLS 重置+15 超时+4 内容类型，
// toolchain#296）；Bash curl 每次要会话自己试错（直连失败→想梯子→试镜像=
// 2~5 轮请求）。本工具一次调用自动走完回退链，tried 数组全链透明。
//
// 领域致命项（task/2026-09-21-zb-netfetch网络回退.md）：
//  1. 4xx 不回退——镜像救不了不存在的资源（≠网络问题），徒增流量与误判
//  2. 每段超时独立（timeout_ms/段）；TLS 默认校验不放宽
//  3. save_to 绝对路径强制；max_bytes 内存上限防误拉巨物
//  4. preview 仅 text 类 Content-Type——二进制不进上下文
//  5. 配置损坏/缺失 fail-open 用内置缺省表

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"zb/internal/paths"
)

const (
	nfDefaultTimeoutMS = 10_000
	nfDefaultPreview   = 4096
	nfDefaultMaxBytes  = 32 << 20 // 32 MiB
)

// ---- 配置（<数据根>/net-mirror.json，guard-rules.json 同范式）----

// MirrorRule 是一条镜像重写规则：host 精确匹配 match_host。
//   - type=prefix：new = target + 原 URL 全串（gh-proxy 形态：
//     https://gh-proxy.com/https://github.com/o/r/...）
//   - type=host：host 换成 target（target 可含路径段，如 aliyun 的 /pypi），
//     path 与 query 原样保留
type MirrorRule struct {
	MatchHost string `json:"match_host"`
	Type      string `json:"type"` // "prefix" | "host"
	Target    string `json:"target"`
}

type netMirrorConfig struct {
	Proxy   string       `json:"proxy"`
	Mirrors []MirrorRule `json:"mirrors"`
}

// nfBuiltinConfig 内置缺省表（镜像站时效性强，用户可改 net-mirror.json 覆盖；
// gh-proxy 类前缀站可用性随时间漂移，失败时 tried 数组会明示，再换站编辑配置）。
var nfBuiltinConfig = netMirrorConfig{
	Proxy: "http://127.0.0.1:7890",
	Mirrors: []MirrorRule{
		{MatchHost: "github.com", Type: "prefix", Target: "https://gh-proxy.com/"},
		{MatchHost: "raw.githubusercontent.com", Type: "prefix", Target: "https://gh-proxy.com/"},
		{MatchHost: "pypi.org", Type: "host", Target: "mirrors.aliyun.com/pypi"},
		{MatchHost: "proxy.golang.org", Type: "host", Target: "goproxy.cn"},
		{MatchHost: "registry.npmjs.org", Type: "host", Target: "registry.npmmirror.com"},
		{MatchHost: "huggingface.co", Type: "host", Target: "hf-mirror.com"},
	},
}

// loadNetMirrorConfig 读数据根配置；缺失/损坏/字段空 fail-open 用内置表
// （每次调用重读：用户改文件立即生效，无热失效问题）。
func loadNetMirrorConfig(dataRoot string) netMirrorConfig {
	if dataRoot != "" {
		b, err := os.ReadFile(filepath.Join(dataRoot, "net-mirror.json"))
		if err == nil {
			var c netMirrorConfig
			if json.Unmarshal(b, &c) == nil && (c.Proxy != "" || len(c.Mirrors) > 0) {
				return c
			}
		}
	}
	return nfBuiltinConfig
}

// rewriteMirrorURL 按 rule 重写 u；不匹配规则类型返回原串。
func rewriteMirrorURL(rawURL string, rule MirrorRule) string {
	if rule.MatchHost == "" || rule.Target == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() != rule.MatchHost {
		return rawURL
	}
	switch rule.Type {
	case "prefix":
		return strings.TrimRight(rule.Target, "/") + "/" + rawURL
	case "host":
		tu, err := url.Parse("https://" + strings.TrimPrefix(strings.TrimPrefix(rule.Target, "https://"), "http://"))
		if err != nil {
			return rawURL
		}
		u.Host = tu.Host // 只换 host，scheme/path/query 原样（协议与 host 替换正交）
		if strings.Contains(rule.Target, "/") {
			// target 含路径段（aliyun /pypi）：并进 path 前缀
			tp := strings.SplitN(strings.TrimPrefix(strings.TrimPrefix(rule.Target, "https://"), "http://"), "/", 2)
			if len(tp) == 2 && tp[1] != "" {
				u.Path = "/" + tp[1] + u.Path
			}
		}
		return u.String()
	}
	return rawURL
}

// ---- 工具入参与返回 ----

type netFetchArgs struct {
	URL          string `json:"url"`
	TimeoutMS    int    `json:"timeout_ms"`
	SaveTo       string `json:"save_to"`
	PreviewBytes int    `json:"preview_bytes"`
	MaxBytes     int    `json:"max_bytes"`
}

type nfAttempt struct {
	Step  string `json:"step"` // direct / proxy / mirror:<match_host>(-direct)
	URL   string `json:"url"`
	Err   string `json:"err,omitempty"`
	Code  int    `json:"code,omitempty"`
	Final bool   `json:"final,omitempty"` // 该段产出最终响应体
}

type netFetchOutcome struct {
	OK           bool        `json:"ok"`
	Via          string      `json:"via"` // direct | proxy | mirror:<host> | ""
	StatusCode   int         `json:"status_code"`
	ContentType  string      `json:"content_type,omitempty"`
	Bytes        int64       `json:"bytes"`
	SHA256       string      `json:"sha256,omitempty"`
	SavedPath    string      `json:"saved_path,omitempty"`
	Preview      string      `json:"preview,omitempty"`
	URLEffective string      `json:"url_effective"`
	Tried        []nfAttempt `json:"tried"`
	Err          string      `json:"err,omitempty"`
}

// handleNetFetch 是 net_fetch 工具体入口：组装数据根配置后走回退链。
func (s *Server) handleNetFetch(a netFetchArgs) netFetchOutcome {
	return fetchWithFallback(loadNetMirrorConfig(paths.DataRoot()), a)
}

// fetchWithFallback 是回退链纯逻辑（测试注入 config 与 httptest URL）：
// direct → proxy → 逐镜像 direct。4xx 不回退；每段独立超时。
func fetchWithFallback(cfg netMirrorConfig, a netFetchArgs) netFetchOutcome {
	out := netFetchOutcome{URLEffective: a.URL}
	if u, err := url.Parse(a.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		out.Err = "url 必填且为合法 http/https 绝对地址"
		return out
	}
	timeout := time.Duration(nfNormTimeout(a.TimeoutMS)) * time.Millisecond
	maxBytes := int64(nfNormPositive(a.MaxBytes, nfDefaultMaxBytes))
	previewN := nfNormPositive(a.PreviewBytes, nfDefaultPreview)
	if a.SaveTo != "" && !filepath.IsAbs(a.SaveTo) {
		out.Err = "save_to 必须绝对路径（拒绝相对路径防落盘位置漂移）"
		return out
	}

	// 段序列：direct、proxy、镜像重写后的 direct（镜像在国内不需要梯子）
	type step struct {
		name  string
		u     string
		proxy bool
	}
	steps := []step{{"direct", a.URL, false}}
	if cfg.Proxy != "" {
		steps = append(steps, step{"proxy", a.URL, true})
	}
	for _, r := range cfg.Mirrors {
		if rw := rewriteMirrorURL(a.URL, r); rw != a.URL {
			steps = append(steps, step{"mirror:" + r.MatchHost, rw, false})
		}
	}

	for _, st := range steps {
		code, ctype, body, aerr, fatal := nfGet(st.u, st.proxy, cfg.Proxy, timeout, maxBytes)
		if aerr != "" {
			out.Tried = append(out.Tried, nfAttempt{Step: st.name, URL: st.u, Err: aerr})
			if fatal { // 超限/读体错=已拿到响应后的问题，镜像救不了，终止链
				out.Err = aerr
				return out
			}
			continue
		}
		if code >= 400 {
			// 4xx/5xx 语义分离：4xx=资源不存在不回退；5xx=服务端故障继续回退
			if code < 500 {
				out.StatusCode, out.ContentType, out.Bytes = code, ctype, int64(len(body))
				out.Tried = append(out.Tried, nfAttempt{Step: st.name, URL: st.u, Code: code, Final: true})
				out.Err = fmt.Sprintf("HTTP %d（资源不存在或无权限，不走镜像回退）", code)
				return out
			}
			out.Tried = append(out.Tried, nfAttempt{Step: st.name, URL: st.u, Code: code})
			continue
		}
		// 成功：组装返回
		out.OK, out.Via, out.StatusCode = true, st.name, code
		out.ContentType, out.Bytes = ctype, int64(len(body))
		out.URLEffective = st.u
		sum := sha256.Sum256(body)
		out.SHA256 = hex.EncodeToString(sum[:])
		if nfIsTextual(ctype, body) {
			if len(body) > previewN {
				out.Preview = string(body[:previewN]) + "\n…[截断]"
			} else {
				out.Preview = string(body)
			}
		}
		if a.SaveTo != "" {
			if err := os.WriteFile(a.SaveTo, body, 0o600); err != nil {
				out.Err = "落盘失败: " + err.Error() // 抓取成功但落盘失败：ok 保持 true，err 提示
				out.Tried = append(out.Tried, nfAttempt{Step: st.name, URL: st.u, Code: code, Final: true})
				return out
			}
			out.SavedPath = a.SaveTo
		}
		out.Tried = append(out.Tried, nfAttempt{Step: st.name, URL: st.u, Code: code, Final: true})
		return out
	}
	out.Err = "全部回退段失败（直连/梯子/镜像）"
	return out
}

// nfGet 单段抓取：限 maxBytes、跟随重定向（默认 10 跳）、proxy 非空走代理。
// fatal=true 表示错误发生在拿到响应之后（读体/超限）或配置层（代理地址非法）
// ——镜像救不了，调用方应终止回退链。
func nfGet(rawURL string, useProxy bool, proxy string, timeout time.Duration, maxBytes int64) (code int, ctype string, body []byte, errStr string, fatal bool) {
	client := &http.Client{Timeout: timeout}
	if useProxy && proxy != "" {
		pu, err := url.Parse(proxy)
		if err != nil {
			return 0, "", nil, "代理地址非法: " + err.Error(), true
		}
		client.Transport = &http.Transport{Proxy: http.ProxyURL(pu)}
	}
	resp, err := client.Get(rawURL)
	if err != nil {
		return 0, "", nil, err.Error(), false
	}
	defer resp.Body.Close()
	ctype = resp.Header.Get("Content-Type")
	limited := io.LimitReader(resp.Body, maxBytes+1)
	b, rerr := io.ReadAll(limited)
	if rerr != nil {
		return resp.StatusCode, ctype, nil, "读响应体: " + rerr.Error(), true
	}
	if int64(len(b)) > maxBytes {
		return resp.StatusCode, ctype, nil, fmt.Sprintf("响应体超 %d 字节上限", maxBytes), true
	}
	return resp.StatusCode, ctype, b, "", false
}

// nfIsTextual 判定预览安全性：Content-Type 文本族，或无类型但 body 恰为
// 合法 UTF-8（部分镜像站/CDN 缺 Content-Type，限 8 倍预览长防大样本误判）。
func nfIsTextual(ctype string, body []byte) bool {
	ct := strings.ToLower(ctype)
	for _, p := range []string{"text/", "json", "xml", "javascript", "yaml", "csv"} {
		if strings.Contains(ct, p) {
			return true
		}
	}
	return ctype == "" && len(body) <= nfDefaultPreview*8 && utf8.Valid(body)
}

func nfNormTimeout(ms int) int {
	if ms <= 0 {
		return nfDefaultTimeoutMS
	}
	if ms > maxTimeoutMS {
		return maxTimeoutMS
	}
	return ms
}

func nfNormPositive(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
