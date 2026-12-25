package main

// 部署效果判定与 run_exec 命令判定测试（2026-12-25 REQ-019 修正）：
// 效果判定优先（当前 exe 构建提交 + 6h 窗口 + dedup，不受 tool_name 限制），
// 命令判定兜底（run_exec exe+args 拼命令行走词级判定）。假根零真实环境。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// stubDeployedRevision 替换包级 deployedRevision 来源（测试替身，Cleanup 还原）。
func stubDeployedRevision(t *testing.T, rev string, modified, ok bool) {
	t.Helper()
	old := deployedRevision
	deployedRevision = func() (string, bool, bool) { return rev, modified, ok }
	t.Cleanup(func() { deployedRevision = old })
}

// runExecPayload 构造 run_exec 工具的 PostToolUse payload。
func runExecPayload(t *testing.T, cwd, exe string, args []string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"tool_name":     "mcp__zb__run_exec",
		"session_id":    "sess-deploy",
		"cwd":           cwd,
		"tool_input":    map[string]any{"exe": exe, "args": args},
		"tool_response": "ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// ledgerDeploys 读台账库全部 deploy 事件（按 seq 升序）。
func ledgerDeploys(t *testing.T, dataDir, repo string) []ledger.Event {
	t.Helper()
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatalf("读台账事件: %v", err)
	}
	var out []ledger.Event
	for _, e := range evs {
		if e.Kind == "deploy" {
			out = append(out, e)
		}
	}
	return out
}

func TestPostToolDeployEffect(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-eff")
	sha, _, _, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stubDeployedRevision(t, sha, true, true)
	// 非 Bash 工具（run_exec 执行普通命令）也要能触发效果判定
	payload := runExecPayload(t, repo, "echo", []string{"hi"})
	var warn strings.Builder

	// ① 首次调用记一条 deploy:<rev>，payload 含 via=exe + modified=true
	recordLedgerCommit(payload, dataDir, &warn, time.Now())
	deploys := ledgerDeploys(t, dataDir, repo)
	if len(deploys) != 1 || deploys[0].Ref != sha {
		t.Fatalf("应记 1 条 deploy ref=%s，实得 %+v", sha, deploys)
	}
	var pl struct {
		SHA      string `json:"sha"`
		Via      string `json:"via"`
		Modified *bool  `json:"modified"`
	}
	if err := json.Unmarshal([]byte(deploys[0].Payload), &pl); err != nil {
		t.Fatalf("payload 非法: %v (%q)", err, deploys[0].Payload)
	}
	if pl.SHA != sha || pl.Via != "exe" || pl.Modified == nil || !*pl.Modified {
		t.Fatalf("payload 应含 via=exe modified=true: %q", deploys[0].Payload)
	}

	// ② 同 rev 再调不重复记（deploy:<rev> 已存在）
	recordLedgerCommit(payload, dataDir, &warn, time.Now())
	if n := len(ledgerDeploys(t, dataDir, repo)); n != 1 {
		t.Fatalf("同 rev 重复调用不应再记，实得 %d", n)
	}

	// ③ rev 不在仓库里不记（非该 exe 源码仓库）
	stubDeployedRevision(t, strings.Repeat("0", 40), true, true)
	recordLedgerCommit(payload, dataDir, &warn, time.Now())
	if n := len(ledgerDeploys(t, dataDir, repo)); n != 1 {
		t.Fatalf("rev 不在仓库不应记，实得 %d", n)
	}

	// ④ 无台账库不建库不记
	stubDeployedRevision(t, sha, true, true)
	emptyData := t.TempDir()
	recordLedgerCommit(payload, emptyData, &warn, time.Now())
	if _, serr := os.Stat(ledger.Dir(emptyData)); !os.IsNotExist(serr) {
		t.Fatalf("无台账库不应建库目录，stat err=%v", serr)
	}

	// ⑤ exe 修改时间早于 6h 窗口外（注入 now 拨后 7h）→ 跳过效果判定，不开库不记
	dataDir2, repo2 := newLedgerGitRepo(t, "sess-eff2")
	sha2, _, _, err := ledger.GitHead(repo2, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stubDeployedRevision(t, sha2, true, true)
	recordLedgerCommit(runExecPayload(t, repo2, "echo", []string{"hi"}), dataDir2, &warn, time.Now().Add(7*time.Hour))
	if n := len(ledgerDeploys(t, dataDir2, repo2)); n != 0 {
		t.Fatalf("6h 窗口外不应记 deploy，实得 %d", n)
	}
	if warn.Len() != 0 {
		t.Fatalf("正常路径不应有 stderr 输出: %s", warn.String())
	}
}

func TestPostToolRunExecDeployCommand(t *testing.T) {
	stubDeployedRevision(t, "", false, false)
	dataDir, repo := newLedgerGitRepo(t, "sess-re")
	head, _, _, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var warn strings.Builder

	// run_exec 拼命令行命中命令判定（cmd /c ...\deploy-e.cmd）
	recordLedgerCommit(runExecPayload(t, repo, "cmd", []string{"/c", `X\scripts\deploy-e.cmd`}), dataDir, &warn, time.Now())
	deploys := ledgerDeploys(t, dataDir, repo)
	if len(deploys) != 1 || deploys[0].Ref != head {
		t.Fatalf("run_exec 部署命令应记 1 条 deploy ref=%s，实得 %+v", head, deploys)
	}
	var pl struct {
		SHA      string `json:"sha"`
		Via      string `json:"via"`
		Modified *bool  `json:"modified"`
	}
	if err := json.Unmarshal([]byte(deploys[0].Payload), &pl); err != nil {
		t.Fatalf("payload 非法: %v (%q)", err, deploys[0].Payload)
	}
	if pl.Via != "cmd" || pl.Modified != nil {
		t.Fatalf("命令判定 payload 应 via=cmd 且无 modified: %q", deploys[0].Payload)
	}

	// 只读查看（grep deploy-e.cmd）不命中
	recordLedgerCommit(runExecPayload(t, repo, "grep", []string{"-n", "deploy-e.cmd", "scripts/deploy-e.cmd"}), dataDir, &warn, time.Now())
	if n := len(ledgerDeploys(t, dataDir, repo)); n != 1 {
		t.Fatalf("grep 只读查看不应命中，实得 %d", n)
	}

	// 真实误记形态：Bash 补台账文字里提到 deploy-e 不命中
	noise := budgetLedgerPayload(t, repo,
		`zb ledger update REQ-014 --project "F:/x" --deliverable "task verify / test.sh / deploy-e 自动门"`, "ok")
	recordLedgerCommit(noise, dataDir, &warn, time.Now())
	if n := len(ledgerDeploys(t, dataDir, repo)); n != 1 {
		t.Fatalf("补台账文字提及 deploy-e 不应命中，实得 %d", n)
	}
	if warn.Len() != 0 {
		t.Fatalf("正常路径不应有 stderr 输出: %s", warn.String())
	}
}
