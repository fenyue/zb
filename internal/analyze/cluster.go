// cluster.go 实现 T6 错误签名聚类：窗口内全部 tool error part 的
// state.error 文本 → 归一化签名 → 同签名达到阈值 → candidate 表
// 按签名 upsert（draft 含代表原文/会话列表/计数/时间线/分片建议）。
package analyze

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"zb/internal/store"
)

// ClusterStat 是一次窗口聚类结果摘要（stdout/Result 可见性）。
// 字段口径均为重跑稳定值（同窗口重跑 Result 不漂移）：达阈值签名数与
// 库内 candidate 总数；不区分本次新建/更新（那是动作描述，重跑必变）。
type ClusterStat struct {
	Signatures int `json:"signatures"` // 本窗口达阈值签名数
	Candidates int `json:"candidates"` // 库内 candidate 总数（含 promoted/dismissed）
}

// 签名归一化常量：签名截断 120 rune；代表原文截断 300 rune；
// 入簇阈值默认 3（--cluster-min 覆盖，1 也可用）。
const (
	signatureMaxRunes = 120
	representMaxRunes = 300
	defaultClusterMin = 3
)

var (
	// Windows 路径（盘符）：保留左边界，路径主体替换。先于 hex/num 执行——
	// 路径段常含长 hex 与纯数字（哈希/临时名），先归并成 <path>。
	// 左边界排除字母数字：防 "https://" 的 "s:" 误命中（其前是字母）。
	reWinPath = regexp.MustCompile(`(^|[^0-9a-z])[a-z]:[\\/][^\s'` + "`" + `"]*`)
	// Unix 绝对路径 / ~ 家目录路径：以行首或空白为左边界。
	reUnixPath = regexp.MustCompile(`(^|\s)(~|/)[^\s'` + "`" + `"]*`)
	reHex8     = regexp.MustCompile(`\b[0-9a-f]{8,}\b`)
	reNumber   = regexp.MustCompile(`\b\d+\b`)
	reSpace    = regexp.MustCompile(`\s+`)

	// 路径主体定位子式（配合 replacePath 拆 head/body/tail）。不锚定 ^：
	// 匹配串 m 以左边界字符（空格等，非字母数字）开头，首个 body 出现处
	// 即主体起点——边界字符不可能抢先命中 body 模式。
	winBodyRe  = regexp.MustCompile(`[a-z]:[\\/]`)
	unixBodyRe = regexp.MustCompile(`[~/]`)
)

// replacePath 把路径正则匹配替换为 <path>，同时把匹配尾部的分隔标点
// （":;,."，如 "C:\x\y.txt: 消息" 的冒号）保留在占位符之后——路径字符类
// 贪婪会连吞该标点，直接整体替换会丢掉原文的结构分隔符，使不同句式错聚。
func replacePath(re, bodyRe *regexp.Regexp, s string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		loc := bodyRe.FindStringIndex(m)
		if loc == nil {
			return m // 不可达（外层正则保证形态）：原样返回
		}
		head, rest := m[:loc[0]], m[loc[0]:]
		core := strings.TrimRight(rest, ":;,.")
		if core == "" {
			return m // 防御：body 最短 2 字符（"c:\"），实际不可达
		}
		return head + "<path>" + rest[len(core):]
	})
}

// signatureOf 归一化错误文本 → 聚类签名。步骤（顺序敏感）：
// 去前后空白与引号 → 小写 → Windows/Unix/~ 路径→<path> → ≥8 位 hex→<hex> →
// 纯数字→<num> → 连续空白折叠 → 截前 120 rune。归一化文本即 signature。
func signatureOf(errText string) string {
	s := strings.Trim(strings.TrimSpace(errText), "'\"`")
	s = strings.ToLower(s)
	s = replacePath(reWinPath, winBodyRe, s)
	s = replacePath(reUnixPath, unixBodyRe, s)
	s = reHex8.ReplaceAllString(s, "<hex>")
	s = reNumber.ReplaceAllString(s, "<num>")
	s = reSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	return truncateRunes(s, signatureMaxRunes)
}

// SignatureOf 是 signatureOf 的导出薄包装（lessons_submit 提交通道对
// summary 求签名，与聚类签名同源可比）。算法零改动——动算法=与库内
// 存量签名不可比（领域致命项 3）。
func SignatureOf(errText string) string { return signatureOf(errText) }

// truncateRunes 按 rune 截断（禁字节切半多字节字符）。
func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// suggestShard 按 error 文本特征猜 promote 分片（仅建议，最终人定）：
// MSYS/Git Bash→windows（先于 toolchain 判定，"git bash" 含 "bash"）；
// bash/sed/awk→toolchain；zcode/Agent/Edit/Write→zcode；默认 general。
func suggestShard(errText string) string {
	t := strings.ToLower(errText)
	switch {
	case strings.Contains(t, "msys") || strings.Contains(t, "git bash"):
		return "windows"
	case strings.Contains(t, "bash") || strings.Contains(t, "sed") || strings.Contains(t, "awk"):
		return "toolchain"
	case strings.Contains(t, "zcode") || strings.Contains(t, "agent") ||
		strings.Contains(t, "edit") || strings.Contains(t, "write"):
		return "zcode"
	}
	return "general"
}

// sigGroup 是一个签名聚簇的窗口内材料。
type sigGroup struct {
	parts     []ToolError
	textCount map[string]int // 归一化文本 → 出现次数（代表原文选举）
}

// clusterCandidates 聚类主入口：窗口内 error part 按签名分组，count≥min 的
// 签名 upsert 进 candidate 表。幂等口径：draft.WindowCounts 按"窗口串→次数"
// 记账，重跑同窗口覆盖同键（结果不变），跨窗口自然累加。
// ClusterMin：0（未设）与非法负值=默认 3；显式 1 也可用（孤例入簇）。
func (o Options) clusterCandidates(st *store.Store, errParts []ToolError, now time.Time) (*ClusterStat, error) {
	min := o.ClusterMin
	if min < 1 {
		min = defaultClusterMin
	}
	window := windowString(o.Since, o.Until)

	groups := map[string]*sigGroup{}
	for _, p := range errParts {
		if p.Message == "" {
			continue // error 值抽取失败（防御：抽取阶段已兜底转串，双保险）
		}
		sig := signatureOf(p.Message)
		if sig == "" {
			continue
		}
		g := groups[sig]
		if g == nil {
			g = &sigGroup{textCount: map[string]int{}}
			groups[sig] = g
		}
		g.parts = append(g.parts, p)
		g.textCount[p.Message]++
	}

	// 签名排序后处理：map 迭代序随机，排序保证重跑库内容与 candidate id 分配确定。
	sigs := make([]string, 0, len(groups))
	for sig := range groups {
		sigs = append(sigs, sig)
	}
	sort.Strings(sigs)

	stat := &ClusterStat{}
	// 忽略表读取失败降级空集（fail-open）：此处仅防御性加固，待审列表
	// 可见性由读侧过滤把关，加固路径不得成为 analyze 主链新单点。
	ignored := map[string]bool{}
	if ig, err := st.IgnoredSignatureSet(); err == nil {
		ignored = ig
	} else {
		log.Printf("clusterCandidates: 读取忽略签名集失败，本次跳过入库加固: %v", err)
	}
	for _, sig := range sigs {
		g := groups[sig]
		if len(g.parts) < min {
			continue
		}
		stat.Signatures++
		// 已忽略签名：跳过入库与 draft 更新（防行累计）；待审列表可见性
		// 由读侧过滤把关，此处仅防御性加固，拦截失败不影响展示正确性。
		if ignored[sig] {
			continue
		}
		draft := buildDraft(g, window)
		existing, ok, err := st.GetCandidateBySignature(sig)
		if err != nil {
			return nil, err
		}
		if ok {
			merged, err := mergeDraft(existing.Draft, draft, window)
			if err != nil {
				return nil, fmt.Errorf("合并 candidate %q: %w", sig, err)
			}
			draftJSON, err := json.Marshal(merged)
			if err != nil {
				return nil, err
			}
			if err := st.UpdateCandidateDraft(existing.ID, merged.Sessions[0], string(draftJSON)); err != nil {
				return nil, err
			}
		} else {
			draftJSON, err := json.Marshal(draft)
			if err != nil {
				return nil, err
			}
			if _, err := st.InsertCandidate(store.Candidate{
				SourceSession: draft.Sessions[0], Signature: sig,
				Draft: string(draftJSON), Created: now.Format(time.RFC3339)}); err != nil {
				return nil, err
			}
		}
	}
	// Candidates=库内总数（重跑稳定；含已处理状态，供 stdout 一眼看待处理量）。
	all, err := st.ListCandidates("")
	if err != nil {
		return nil, err
	}
	stat.Candidates = len(all)
	return stat, nil
}

// buildDraft 由窗口内聚簇构造新 draft（未与既有合并）。
// 日期从 ToolError.Time（epoch ms）派生（双源时间列统一）。
func buildDraft(g *sigGroup, window string) store.CandidateDraft {
	sess := map[string]bool{}
	first, last := "", ""
	for _, p := range g.parts {
		d := dateOf(p.Time)
		sess[p.SessionID] = true
		if first == "" || d < first {
			first = d
		}
		if d > last {
			last = d
		}
	}
	sessions := make([]string, 0, len(sess))
	for s := range sess {
		sessions = append(sessions, s)
	}
	sort.Strings(sessions)

	// 代表原文 = 出现次数最多的原始文本；并列取字典序最小（确定性）。
	rep, repN := "", -1
	for text, n := range g.textCount {
		if n > repN || (n == repN && text < rep) {
			rep, repN = text, n
		}
	}
	return store.CandidateDraft{
		Representative: truncateRunes(rep, representMaxRunes),
		Sessions:       sessions,
		Count:          len(g.parts),
		FirstSeen:      first,
		LastSeen:       last,
		SuggestedShard: suggestShard(rep),
		WindowCounts:   map[string]int{window: len(g.parts)},
	}
}

// pickStr 材料字段透传选择：next 有值取 next（材料来源自身更新语义），
// 否则保留 prev——聚类窗口 draft 的材料字段恒空，merge 重建时保留 prev
// 值，防 analyze 日跑/incrLoop 撞上提交通道签名时静默清空人审材料（P1-2）。
func pickStr(next, prev string) string {
	if next != "" {
		return next
	}
	return prev
}

// mergeDraft 将新窗口 draft 并入既有：WindowCounts 覆盖同窗口键（重跑幂等）
// /追加新窗口键（跨窗口累计），派生字段重算；代表原文/分片建议取新窗口值
// （同窗口重跑结果恒等）。既有 draft 非法 JSON fail-closed 上抛。
func mergeDraft(existingJSON string, next store.CandidateDraft, window string) (store.CandidateDraft, error) {
	var prev store.CandidateDraft
	if err := json.Unmarshal([]byte(existingJSON), &prev); err != nil {
		return store.CandidateDraft{}, fmt.Errorf("既有 draft 非法 JSON: %w", err)
	}
	windows := prev.WindowCounts
	if windows == nil {
		windows = map[string]int{}
	}
	windows[window] = next.WindowCounts[window]
	count := 0
	for _, n := range windows {
		count += n
	}
	sess := map[string]bool{}
	for _, s := range prev.Sessions {
		sess[s] = true
	}
	for _, s := range next.Sessions {
		sess[s] = true
	}
	sessions := make([]string, 0, len(sess))
	for s := range sess {
		sessions = append(sessions, s)
	}
	sort.Strings(sessions)
	first, last := prev.FirstSeen, prev.LastSeen
	if next.FirstSeen != "" && (first == "" || next.FirstSeen < first) {
		first = next.FirstSeen
	}
	if next.LastSeen > last {
		last = next.LastSeen
	}
	// 标签同材料字段透传：聚类 next 不产 tags，重建时保留 prev 的提交
	// 标签（wontfix 直入库失败后人工恢复依据；2026-12-03）。
	tags := next.Tags
	if len(tags) == 0 {
		tags = prev.Tags
	}
	return store.CandidateDraft{
		Representative: next.Representative,
		Sessions:       sessions,
		Count:          count,
		FirstSeen:      first,
		LastSeen:       last,
		SuggestedShard: next.SuggestedShard,
		WindowCounts:   windows,
		// 材料字段透传（P1-2）：lessons_submit 的 Summary/RootCause/Fix 与
		// knowledge 候选的 Kind/Title/Shard/Aliases/Body 在聚类 next 中恒空，
		// 重建时保留 prev——analyze 重跑撞提交通道签名时不得整串覆盖清空
		// 人审材料（前端预填门控随之失效）。
		Kind:      pickStr(next.Kind, prev.Kind),
		Title:     pickStr(next.Title, prev.Title),
		Shard:     pickStr(next.Shard, prev.Shard),
		Aliases:   pickStr(next.Aliases, prev.Aliases),
		Summary:   pickStr(next.Summary, prev.Summary),
		Body:      pickStr(next.Body, prev.Body),
		RootCause: pickStr(next.RootCause, prev.RootCause),
		Fix:       pickStr(next.Fix, prev.Fix),
		Tags:      tags,
	}, nil
}
