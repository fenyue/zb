// promote.go 是 candidate 终态决策的共用写通道（HTTP promote 与 CLI
// candidate promote/reject 同源，防两处分头实现漂移）：
// index 库单事务内完成 取号（nextLessonRef）→ 条目入库（addEntryTx，
// 冲突 fail-closed）→ 状态流转+决策留痕（setCandidateStatusNoteTx），
// 任一步失败整体回滚——杜绝"lesson 已入库而 candidate 仍 candidate"中间态
// （重试同 id 会再取新 ref 造成重复条目）；content 落库与 changelog 追加
// 保持 AddEntry 同款提交后顺序（写路径单入口不变量）。前置状态守卫保证
// 幂等——非 candidate 的 id 再 promote/reject 一律显式报错，禁重复入库。
package store

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"zb/internal/parser"
)

// 哨兵错误（errors.Is 判别；HTTP 层据此映射状态码，CLI 层据此非零退出）。
var (
	// ErrCandidateNotFound：id 不存在（HTTP 404）。
	ErrCandidateNotFound = errors.New("candidate 不存在")
	// ErrNotCandidateState：状态非 candidate（HTTP 409；幂等守卫）。
	ErrNotCandidateState = errors.New("candidate 状态不可处理")
	// ErrInput：入参校验失败（HTTP 400）。
	ErrInput = errors.New("输入非法")
)

// markedError 让错误文案保持调用方原文（HTTP/CLI 提示不变），同时携带
// 哨兵供 errors.Is 分类——fmt.Errorf("%w") 会把哨兵文本混进消息，破坏
// 与既有响应的逐字兼容。
type markedError struct {
	msg  string
	mark error
}

func (e *markedError) Error() string { return e.msg }
func (e *markedError) Unwrap() error { return e.mark }

func markf(mark error, format string, args ...any) error {
	return &markedError{msg: fmt.Sprintf(format, args...), mark: mark}
}

// EscapePipes 字段内竖线转义为 \|（lessons 约定），保证拼出的条目行
// " | " 分割恒得 5 字段。HTTP/CLI/共用写通道三处同源用本函数。
func EscapePipes(f string) string { return strings.ReplaceAll(f, "|", `\|`) }

// PromoteInput 是 PromoteCandidate 的入参（字段原样传入，函数内统一
// TrimSpace；Now 供缺省日期与 MM-DD 规范化取当前年份）。
type PromoteInput struct {
	ID        int64
	Shard     string
	Summary   string
	RootCause string
	Fix       string
	Date      string // 缺省=Now 当天；格式透传（MM-DD / YYYY-MM-DD 均可）
	Tags      string // 逗号分隔受控标签（可空；非空时 ValidateTags fail-closed）
	Note      string // 决策留痕（证据摘要：会话 ID+错误码）；可空
	Now       time.Time
}

// PromoteResult 是 promote 成功的返回（新 lesson 条目，立即可被
// query/inject 命中）。
type PromoteResult struct {
	EntryID string
	Shard   string
	Ref     string
	Title   string
	DateRaw string
	Body    string
}

// PromoteCandidate 把一条 candidate 入库为 lesson 并翻转状态（promoted）
// +落留痕。校验口径与既有 HTTP handlePromote 逐字一致：shard 白名单、
// 三字段必填、禁换行（条目=单行不变量）、日期格式。任何校验失败零写入
// （entry/changelog/状态均不动）；写入段为 index 库单事务（见文件头），
// content/changelog 与 AddEntry 同序（entry+fts → content → changelog add）。
func (s *Store) PromoteCandidate(in PromoteInput) (PromoteResult, error) {
	c, ok, err := s.GetCandidate(in.ID)
	if err != nil {
		return PromoteResult{}, err
	}
	if !ok {
		return PromoteResult{}, markf(ErrCandidateNotFound, "candidate %d 不存在", in.ID)
	}
	if c.Status != CandStatusCandidate {
		return PromoteResult{}, markf(ErrNotCandidateState,
			"candidate %d 状态=%q，仅 candidate 可入库", in.ID, c.Status)
	}
	// kind 守卫（与 ApproveKnowledgeCandidate 的反向守卫对称）：knowledge
	// 候选的材料形态（title/body 五字段）不满足 lesson 条目契约（编号|日期|
	// 摘要|根因|模式单行），走本通道会以 lesson 形态拼行入库产出脏数据——
	// 须走 ApproveKnowledgeCandidate（ErrInput→HTTP 400）。
	if c.Kind == KindKnowledge {
		return PromoteResult{}, markf(ErrInput,
			"candidate %d 是 knowledge 候选，请用 knowledge approve 通道入库", in.ID)
	}
	shard := strings.TrimSpace(in.Shard)
	summary := strings.TrimSpace(in.Summary)
	rootCause := strings.TrimSpace(in.RootCause)
	fix := strings.TrimSpace(in.Fix)
	date := strings.TrimSpace(in.Date)
	note := strings.TrimSpace(in.Note)
	if !LessonShards[shard] {
		return PromoteResult{}, markf(ErrInput, "shard 须为 general/cpp/windows/toolchain/zcode/experiment 之一")
	}
	if summary == "" || rootCause == "" || fix == "" {
		return PromoteResult{}, markf(ErrInput, "summary/root_cause/fix 三者必填非空")
	}
	for _, f := range []string{date, summary, rootCause, fix, note} {
		if strings.ContainsAny(f, "\n\r") {
			return PromoteResult{}, markf(ErrInput, "字段禁换行，多段内容用分号/①②连接: %q", f)
		}
	}
	tags := strings.TrimSpace(in.Tags)
	if tags != "" {
		if err := s.ValidateTags(tags); err != nil {
			return PromoteResult{}, markf(ErrInput, "%v", err)
		}
	}
	if date == "" {
		date = in.Now.Format("2006-01-02")
	}
	dateNorm, ok := parser.ParseLessonDate(date, in.Now)
	if !ok {
		return PromoteResult{}, markf(ErrInput, "date %q 非法（须 MM-DD 或 YYYY-MM-DD）", date)
	}

	// 单事务（index 库）原子完成：取号（编号=全库 ref 首数字最大值+1）→
	// entry/fts 插入（冲突 fail-closed，P2-5）→ candidate 状态翻转+留痕
	// （WHERE 附 status='candidate'：并发决策后到者匹配零行→409 回滚）。
	// 任一步失败整体回滚，杜绝"lesson 已入库而 candidate 仍 candidate"
	// 中间态（重试同 id 会再取新 ref 造成重复条目）。
	tx, err := s.index.Begin()
	if err != nil {
		return PromoteResult{}, err
	}
	defer tx.Rollback()
	ref, err := nextLessonRef(tx)
	if err != nil {
		return PromoteResult{}, err
	}
	body := strings.Join([]string{ref, date, EscapePipes(summary),
		EscapePipes(rootCause), EscapePipes(fix)}, " | ")
	p := Payload{
		Kind: KindLesson, Shard: shard, Ref: ref, Title: summary,
		DateRaw: date, DateNorm: dateNorm, HitCount: 1, Body: body, Tags: tags}
	p.ContentHash = HashBody(p.Body)
	entryID, err := addEntryTx(tx, p)
	if err != nil {
		return PromoteResult{}, err
	}
	if err := setCandidateStatusNoteTx(tx, in.ID, CandStatusPromoted, note); err != nil {
		return PromoteResult{}, err
	}
	// 写序与 PutEntry 同构（审计 P2 2026-11-24）：content→event(fsync)→
	// Commit，index 最后提交——旧序在 putContent/appendEvent 失败时
	// candidate 已翻转而事件流无记录（rebuild 静默丢）。
	if err := s.putContent(entryID, p.Body); err != nil {
		return PromoteResult{}, err
	}
	if err := appendEventFn(s, OpAdd, entryID, p); err != nil {
		return PromoteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return PromoteResult{}, err
	}
	return PromoteResult{EntryID: entryID, Shard: shard, Ref: ref, Title: summary,
		DateRaw: date, Body: body}, nil
}

// RejectCandidate 把一条 candidate 显式拒绝（status=rejected+理由留痕）。
// 仅 candidate 状态可拒绝——重复拒绝/已 promoted 的 id 一律报错，防留痕
// 被后到决策覆盖（幂等守卫与 PromoteCandidate 同款）。
func (s *Store) RejectCandidate(id int64, reason string) error {
	c, ok, err := s.GetCandidate(id)
	if err != nil {
		return err
	}
	if !ok {
		return markf(ErrCandidateNotFound, "candidate %d 不存在", id)
	}
	if c.Status != CandStatusCandidate {
		return markf(ErrNotCandidateState,
			"candidate %d 状态=%q，仅 candidate 可拒绝", id, c.Status)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return markf(ErrInput, "reason 必填非空（拒绝须留理由供回溯）")
	}
	if strings.ContainsAny(reason, "\n\r") {
		return markf(ErrInput, "字段禁换行，多段内容用分号/①②连接: %q", reason)
	}
	return s.SetCandidateStatusNote(id, CandStatusRejected, reason)
}
