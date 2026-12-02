package mcp

// batch.go：并发批量执行命令（替代串行命令链）。
//
// 为什么存在：7 天 Bash 审计中可并发的串行链 2,999 条（`a && b && c` 逐条
// 等）。本工具每条命令独立 exe/args/cwd/timeout，信号量控并发（jobs≤8），
// 结果按 index 排序返回——调用方一次拿齐全部退出码与输出摘要。
//
// 领域致命项（task/2026-12-01-zb执行面三工具.md）：
//  1. 并发=信号量+WaitGroup；results 预分配按 index 写，无共享可变状态
//  2. 每命令独立 exec.CommandContext + 复用 runCommand（stdout/stderr 并发
//     排空防死锁、超时整树击杀参照 exec.go/exec_windows.go）
//  3. cwd 空=进程 cwd，相对路径拒绝（与 run_exec 同口径 resolveCwd）
//  4. 单条输出按 max_bytes 保尾截断并标 truncated；单条失败不影响整批

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	batchDefaultJobs     = 4
	batchMaxJobs         = 8
	batchMaxCommands     = 64
	batchDefaultMaxBytes = 64 << 10
	batchMaxBytes        = 128 << 10 // 与执行通道单流缓冲上限一致
)

type batchArgs struct {
	Commands []batchCommand `json:"commands"`
	Jobs     int            `json:"jobs"`
	MaxBytes int            `json:"max_bytes"`
}

type batchCommand struct {
	Exe       string   `json:"exe"`
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd"`
	TimeoutMS int      `json:"timeout_ms"`
}

type batchResult struct {
	Index      int    `json:"index"`
	Exe        string `json:"exe"`
	ExitCode   int    `json:"exit_code"`
	DurMS      int64  `json:"dur_ms"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Truncated  bool   `json:"truncated"`
	TimedOut   bool   `json:"timed_out"`
	SpawnError string `json:"spawn_error,omitempty"`
}

type batchOutcome struct {
	OK         bool          `json:"ok"`
	Total      int           `json:"total"`
	OKCount    int           `json:"ok_count"`
	DurationMS int64         `json:"duration_ms"`
	Results    []batchResult `json:"results"`
}

// handleBatch 是 batch 工具体：只有「commands 为空」算参数错误，单条命令的
// 解析/执行失败进该条 result（spawn_error），整批照常返回。
func (s *Server) handleBatch(a batchArgs) (batchOutcome, error) {
	if len(a.Commands) == 0 {
		return batchOutcome{}, errors.New("commands 必填（非空数组）")
	}
	if len(a.Commands) > batchMaxCommands {
		return batchOutcome{}, fmt.Errorf("commands 最多 %d 条（收到 %d）", batchMaxCommands, len(a.Commands))
	}
	jobs := clampMax(a.Jobs, batchDefaultJobs, batchMaxJobs)
	maxBytes := clampMax(a.MaxBytes, batchDefaultMaxBytes, batchMaxBytes)
	start := time.Now()
	results := make([]batchResult, len(a.Commands))
	sem := make(chan struct{}, jobs)
	var wg sync.WaitGroup
	for i := range a.Commands {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = runBatchOne(i, a.Commands[i], maxBytes)
		}(i)
	}
	wg.Wait()

	out := batchOutcome{
		Total:      len(results),
		Results:    results,
		DurationMS: time.Since(start).Milliseconds(),
	}
	for _, r := range results {
		if r.toolOK() {
			out.OKCount++
		}
	}
	out.OK = out.OKCount == out.Total
	return out, nil
}

// toolOK：成功=有退出码 0 且未超时且无 spawn 错误。
func (r batchResult) toolOK() bool {
	return r.ExitCode == 0 && !r.TimedOut && r.SpawnError == ""
}

// runBatchOne 执行单条命令：exe 解析/cwd 校验/超时语义全部与 run_exec 一致，
// 执行体复用 runCommand（进程树击杀/双流并发采集）。
func runBatchOne(idx int, c batchCommand, maxBytes int) batchResult {
	res := batchResult{Index: idx, Exe: c.Exe, ExitCode: -1}
	exe := strings.TrimSpace(c.Exe)
	if exe == "" {
		res.SpawnError = "exe 必填（可执行文件名或绝对路径）"
		return res
	}
	if !filepath.IsAbs(exe) {
		p, err := exec.LookPath(exe)
		if err != nil {
			res.SpawnError = fmt.Sprintf("exe 不在 PATH 且非绝对路径: %s", exe)
			return res
		}
		exe = p
	}
	cwd, err := resolveCwd(c.Cwd)
	if err != nil {
		res.SpawnError = err.Error()
		return res
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(normTimeoutMS(c.TimeoutMS))*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, c.Args...)
	cmd.Dir = cwd
	out := runCommand(ctx, cmd)
	res.ExitCode = out.ExitCode
	res.DurMS = out.DurationMS
	res.TimedOut = out.TimedOut
	res.SpawnError = out.SpawnError
	var sTr, eTr bool
	res.Stdout, sTr = trimTailBytes(out.Stdout, maxBytes)
	res.Stderr, eTr = trimTailBytes(out.Stderr, maxBytes)
	res.Truncated = sTr || eTr
	return res
}

// trimTailBytes 保留尾部 maxBytes 字节（错误信息在尾部），切口退到 rune 边界。
func trimTailBytes(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := len(s) - maxBytes
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:], true
}
