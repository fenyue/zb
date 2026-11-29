// knowledge_channel.go 是知识入库通道的共用写通道（HTTP submit/approve
// 与 CLI knowledge add/approve 同源，防两处分头实现漂移）：校验器
// （fail-closed，详细度门槛「说明+示例」结构）、kb-<n> 取号器（独立于
// lesson 的 nextLessonRef，扫 kind=knowledge MAX）、审批模式（InsertCandidate
// 挂起待审）、自动模式（AddEntry 直入）、采纳入库（单事务取号→addEntryTx→
// candidate 状态翻转，事务形态照抄 PromoteCandidate；content/changelog 事务
// 外两步与 AddEntry 同序——写路径单入口不变量）。
package store

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// knowledgeMinBodyRunes 是正文的最低 rune 数门槛（「每条知识都要详细」：
// 短文装不下适用条件/结论/坑+验证证据两段结构；rune 计数防按字节数误判
// 中文条目——3 字节汉字按字节算 200 会放过 66 字短文）。
const knowledgeMinBodyRunes = 200

// KnowledgeInput 是知识提交的规范化入参（submit API 与 CLI add 共用；
// 各字段调用方先行 TrimSpace 与否不影响校验——校验器内部按 trim 判空，
// 入库取 trim 后值）。
type KnowledgeInput struct {
	Title   string
	Shard   string // 知识域（INDEX 六域，中文透传；与 importer 同口径不设白名单）
	Aliases string // 检索别名（逗号分隔）
	Summary string // 一句话摘要
	Body    string // 正文 markdown（说明+示例）
}

// ValidateKnowledgeInput 是知识入库共用校验器（fail-closed）：title/shard/
// aliases/summary 四字段必填；body ≥200 rune 且含 ``` 代码围栏或 ≥1 个
// 「## 」小节标题（保证「说明+示例」结构）。全部缺项聚合一次报清（中文
// 逐项），错误携带 ErrInput 哨兵（HTTP 400 / CLI 非零退出）。审批与自动
// 两模式统一过本校验器——auto 不绕过门槛（领域致命项 4）。
func ValidateKnowledgeInput(in KnowledgeInput) error {
	var lacks []string
	if strings.TrimSpace(in.Title) == "" {
		lacks = append(lacks, "title 缺失（标题必填）")
	}
	if strings.TrimSpace(in.Shard) == "" {
		lacks = append(lacks, "shard 缺失（知识域必填）")
	}
	if strings.TrimSpace(in.Aliases) == "" {
		lacks = append(lacks, "aliases 缺失（检索别名必填，逗号分隔）")
	}
	if strings.TrimSpace(in.Summary) == "" {
		lacks = append(lacks, "summary 缺失（一句话摘要必填）")
	}
	if utf8.RuneCountInString(in.Body) < knowledgeMinBodyRunes {
		lacks = append(lacks, fmt.Sprintf("body 过短（%d 字符 < %d，须含完整说明与示例）",
			utf8.RuneCountInString(in.Body), knowledgeMinBodyRunes))
	}
	if !knowledgeBodyStructured(in.Body) {
		lacks = append(lacks, "body 缺示例结构（须含 ``` 代码围栏或至少 1 个「## 」小节标题）")
	}
	if len(lacks) > 0 {
		return markf(ErrInput, "知识条目校验失败：%s", strings.Join(lacks, "；"))
	}
	return nil
}

// knowledgeBodyStructured 判定 body 含 ``` 围栏或行首「## 」小节标题
// （HasPrefix 逐行扫，围栏判定不要求成对——三反引号即示例意图）。
func knowledgeBodyStructured(body string) bool {
	if strings.Contains(body, "```") {
		return true
	}
	for _, ln := range strings.Split(body, "\n") {
		if strings.HasPrefix(ln, "## ") {
			return true
		}
	}
	return false
}

// NextKnowledgeRef 分配下一个 knowledge 编号：kind=knowledge 的 ref 形如
// kb-<n>，取 n 最大值+1。非 kb-<n> 形态的旧 ref（如 "kb-legacy"）不参与
// 取号。独立于 nextLessonRef——两 kind 编号空间互不干扰（禁复用取号器，
// 领域致命项）。
func (s *Store) NextKnowledgeRef() (string, error) { return nextKnowledgeRef(s.index) }

func nextKnowledgeRef(q dbQuerier) (string, error) {
	rows, err := q.Query(`SELECT ref FROM entry WHERE kind=?`, KindKnowledge)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	max := 0
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return "", err
		}
		if n, ok := knowledgeRefNum(ref); ok && n > max {
			max = n
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return fmt.Sprintf("kb-%d", max+1), nil
}

// knowledgeRefNum 解析 kb-<n> 形态 ref 的数字段（n≥1）；其余形态（含
// "kb-legacy" 等历史命名式 ref）返回 false 不参与取号。
func knowledgeRefNum(ref string) (int, bool) {
	if !strings.HasPrefix(ref, "kb-") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(ref, "kb-"))
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// NextEnvRef 分配下一个 env 编号：kind=env 的 ref 形如 env-<n>，取 n 最大值
// +1。独立取号器——三 kind 编号空间互不干扰（禁复用取号器，领域致命项）。
// env add 由 CLI 自动调用（用户不给 ref：环境事实的 slug 是机器可生成的序号，
// 人读靠 title/tags），冲突仅在并发 add 时可能：报错重试即可（同 knowledge
// 直入语义）。
func (s *Store) NextEnvRef() (string, error) {
	rows, err := s.index.Query(`SELECT ref FROM entry WHERE kind=?`, KindEnv)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	max := 0
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return "", err
		}
		if n, ok := envRefNum(ref); ok && n > max {
			max = n
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return fmt.Sprintf("env-%d", max+1), nil
}

// envRefNum 解析 env-<n> 形态 ref 的数字段（n≥1）；其余形态返回 false。
func envRefNum(ref string) (int, bool) {
	if !strings.HasPrefix(ref, "env-") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(ref, "env-"))
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// knowledgePayload 由规范化入参构造 entry 载荷（importer.ImportKnowledge
// 同构：DateRaw/HitCount 零值，body 全文）。
func knowledgePayload(shard, ref string, in KnowledgeInput) Payload {
	return Payload{
		Kind: KindKnowledge, Shard: shard, Ref: ref, Title: in.Title,
		Summary: in.Summary, Aliases: in.Aliases, Body: in.Body,
	}
}

// InsertKnowledgeCandidate 是审批模式（缺省）：校验器通过后把完整入库
// 材料包挂起为 knowledge 候选（status=candidate 待 /kb 人审），零写入
// entry——绝不自动 promote（candidate 闭环哲学）。draft 复用
// CandidateDraft 的 knowledge 材料字段；signature 用 "knowledge:" 前缀
// 标识（不与错误聚类签名碰撞，无 UNIQUE 约束可重复提交同标题）。
// created 由调用方给定（HTTP=now，CLI=now）。
func (s *Store) InsertKnowledgeCandidate(in KnowledgeInput, created string) (int64, error) {
	if err := ValidateKnowledgeInput(in); err != nil {
		return 0, err
	}
	t := strings.TrimSpace(in.Title)
	sh := strings.TrimSpace(in.Shard)
	draft, err := json.Marshal(CandidateDraft{
		Kind: KindKnowledge, Title: t, Shard: sh, Aliases: strings.TrimSpace(in.Aliases),
		Summary: strings.TrimSpace(in.Summary), Body: in.Body,
	})
	if err != nil {
		return 0, fmt.Errorf("序列化 knowledge draft: %w", err)
	}
	return s.InsertCandidate(Candidate{
		SourceSession: "manual", Signature: "knowledge:" + sh + ":" + t,
		Draft: string(draft), Created: created, Kind: KindKnowledge,
	})
}

// AddKnowledgeDirect 是自动模式（显式选择）：校验器通过后取号 kb-<n>
// 直接 AddEntry 入库。取号与写入间存在竞态窗口（两写者同取 kb-<n>），
// 后到者由 UNIQUE(kind,shard,ref) 兜底报 ErrConflict（AddEntry fail-closed
// 语义），调用方映射 409 由客户端重试——与 CLI candidate promote 同口径
// 不内建自动重试。
func (s *Store) AddKnowledgeDirect(in KnowledgeInput) (ref, entryID string, err error) {
	if err := ValidateKnowledgeInput(in); err != nil {
		return "", "", err
	}
	ref, err = s.NextKnowledgeRef()
	if err != nil {
		return "", "", err
	}
	entryID, err = s.AddEntry(knowledgePayload(strings.TrimSpace(in.Shard), ref, in))
	if err != nil {
		return "", "", err
	}
	return ref, entryID, nil
}

// KnowledgeApproveInput 是采纳入库入参：五字段均可编辑覆盖，空串=回落
// draft 原值（/kb 人审可改后采纳）；Note 是决策留痕（CLI 可传）。
type KnowledgeApproveInput struct {
	ID      int64
	Title   string
	Shard   string
	Aliases string
	Summary string
	Body    string
	Note    string
	Now     time.Time
}

// KnowledgeApproveResult 是采纳成功的返回（新 knowledge 条目，立即可被
// query/inject 命中）。
type KnowledgeApproveResult struct {
	EntryID string
	Shard   string
	Ref     string
	Title   string
}

// ApproveKnowledgeCandidate 把一条 knowledge 候选人审采纳入库并翻转状态
// （promoted）+落留痕。前置守卫（幂等，领域致命项 3）：id 不存在→
// ErrCandidateNotFound；状态非 candidate→ErrNotCandidateState（重复采纳
// 显式报错非重复入库）；kind 非 knowledge→ErrInput（lesson 候选须走
// PromoteCandidate 通道）。可编辑字段空串回落 draft 值→统一过共用校验器
// （人审编辑同样受详细度门槛约束）。事务形态照抄 PromoteCandidate：index
// 单事务 取号→addEntryTx（冲突 fail-closed）→setCandidateStatusNoteTx
// （status='candidate' 守卫：并发采纳后到者匹配零行→409 整体回滚，多取的
// kb-<n> 编号作废不残留），任一步失败整体回滚；content/changelog 事务外
// 两步与 AddEntry 同序。
func (s *Store) ApproveKnowledgeCandidate(in KnowledgeApproveInput) (KnowledgeApproveResult, error) {
	c, ok, err := s.GetCandidate(in.ID)
	if err != nil {
		return KnowledgeApproveResult{}, err
	}
	if !ok {
		return KnowledgeApproveResult{}, markf(ErrCandidateNotFound, "candidate %d 不存在", in.ID)
	}
	if c.Status != CandStatusCandidate {
		return KnowledgeApproveResult{}, markf(ErrNotCandidateState,
			"candidate %d 状态=%q，仅 candidate 可入库", in.ID, c.Status)
	}
	if c.Kind != KindKnowledge {
		return KnowledgeApproveResult{}, markf(ErrInput,
			"candidate %d 是 %s 候选，knowledge 采纳仅限 knowledge 候选", in.ID, c.Kind)
	}
	var d CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		return KnowledgeApproveResult{}, markf(ErrInput, "candidate %d draft 非法 JSON: %v", in.ID, err)
	}
	// 可编辑字段：请求显式值优先，空串回落 draft 原值。
	kin := KnowledgeInput{Title: in.Title, Shard: in.Shard, Aliases: in.Aliases,
		Summary: in.Summary, Body: in.Body}
	if strings.TrimSpace(kin.Title) == "" {
		kin.Title = d.Title
	}
	if strings.TrimSpace(kin.Shard) == "" {
		kin.Shard = d.Shard
	}
	if strings.TrimSpace(kin.Aliases) == "" {
		kin.Aliases = d.Aliases
	}
	if strings.TrimSpace(kin.Summary) == "" {
		kin.Summary = d.Summary
	}
	if strings.TrimSpace(kin.Body) == "" {
		kin.Body = d.Body
	}
	if err := ValidateKnowledgeInput(kin); err != nil {
		return KnowledgeApproveResult{}, err
	}
	note := strings.TrimSpace(in.Note)
	if note == "" {
		note = "知识候选人审采纳（来源：manual 提交）"
	}

	tx, err := s.index.Begin()
	if err != nil {
		return KnowledgeApproveResult{}, err
	}
	defer tx.Rollback()
	ref, err := nextKnowledgeRef(tx)
	if err != nil {
		return KnowledgeApproveResult{}, err
	}
	p := knowledgePayload(strings.TrimSpace(kin.Shard), ref, kin)
	p.ContentHash = HashBody(p.Body)
	entryID, err := addEntryTx(tx, p)
	if err != nil {
		return KnowledgeApproveResult{}, err
	}
	if err := setCandidateStatusNoteTx(tx, in.ID, CandStatusPromoted, note); err != nil {
		return KnowledgeApproveResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return KnowledgeApproveResult{}, err
	}
	if err := s.putContent(entryID, p.Body); err != nil {
		return KnowledgeApproveResult{}, err
	}
	if err := s.appendEvent(OpAdd, entryID, p); err != nil {
		return KnowledgeApproveResult{}, err
	}
	return KnowledgeApproveResult{EntryID: entryID, Shard: p.Shard, Ref: ref,
		Title: p.Title}, nil
}
