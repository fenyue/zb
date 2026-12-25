package main

// REQ-019 敏感面破坏性测试第二轮（2026-12-25）：部署效果判定边界（无 vcs
// 信息 / 6h 窗口恰界 / exe mtime 未来 / 并发 / 响应失败门是否影响效果判定）、
// 词级命令判定端到端（Bash 与 run_exec 输入）。假根零真实环境。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"zb/internal/ledger"
)

// d2IsolateGitEnvAt 隔离 git 环境：空 global 配置、无系统配置、HOME 假根、
// 向上查找边界为 base 的上一级（t.Setenv 不可与 t.Parallel 同用）。
func d2IsolateGitEnvAt(t *testing.T, base string) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(base))
}

// d2GitRepo 临时隔离 git 仓库（含一笔初始提交）。
func d2GitRepo(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	d2IsolateGitEnvAt(t, base)
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "init", "-q")
	gitIn(t, repo, nil, "config", "user.email", "d2@example.com")
	gitIn(t, repo, nil, "config", "user.name", "d2")
	gitIn(t, repo, nil, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", "-A")
	gitIn(t, repo, nil, "commit", "-q", "-m", "feat: REQ-001 init")
	return repo
}

// d2LedgerRepo 隔离 git 仓 + 已有项目台账库（含初始 commit 事件）。
func d2LedgerRepo(t *testing.T) (dataDir, repo string) {
	t.Helper()
	repo = d2GitRepo(t)
	dataDir = filepath.Join(filepath.Dir(repo), "data")
	st, err := ledger.Open(dataDir, repo)
	if err != nil {
		t.Fatalf("Open ledger: %v", err)
	}
	sha, ct, subj, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	if err := st.RecordCommit(sha, ct, subj, "sess-d2", nil); err != nil {
		st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir, repo
}

// d2RunExecPayloadAny run_exec payload 任意 tool_input/tool_response 形态。
func d2RunExecPayloadAny(t *testing.T, cwd string, toolInput map[string]any, response any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"tool_name":     "mcp__zb__run_exec",
		"session_id":    "sess-d2",
		"cwd":           cwd,
		"tool_input":    toolInput,
		"tool_response": response,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// d2DeployMeta 解析 deploy 事件 payload 的 via/modified。
func d2DeployMeta(t *testing.T, e ledger.Event) (via string, modified *bool) {
	t.Helper()
	var p struct {
		SHA      string `json:"sha"`
		Via      string `json:"via"`
		Modified *bool  `json:"modified"`
	}
	if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
		t.Fatalf("deploy payload 非法: %v (%q)", err, e.Payload)
	}
	return p.Via, p.Modified
}

// TestDestructive2DeployEffectNoVCSNoMisrecord 无 vcs 信息（ok=false）时不得
// 崩溃、不得建库、不得误记 deploy。
func TestDestructive2DeployEffectNoVCSNoMisrecord(t *testing.T) {
	stubDeployedRevision(t, "", false, false)
	// 无台账库 + 普通非部署命令：不建库不报错
	repo := d2GitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	var warn strings.Builder
	recordLedgerCommit(runExecPayload(t, repo, "echo", []string{"hi"}), dataDir, &warn, time.Now())
	if _, err := os.Stat(ledger.Dir(dataDir)); !os.IsNotExist(err) {
		t.Errorf("[FINDING-P1] 无 vcs 信息且非部署命令仍创建台账目录: stat err=%v", err)
	}
	if warn.Len() != 0 {
		t.Errorf("正常路径不应有 stderr 输出: %s", warn.String())
	}
	// 有台账库：仅原有 commit 事件，无 deploy
	d2, r2 := d2LedgerRepo(t)
	stubDeployedRevision(t, "", false, false)
	warn.Reset()
	recordLedgerCommit(runExecPayload(t, r2, "echo", []string{"hi"}), d2, &warn, time.Now())
	if n := len(ledgerDeploys(t, d2, r2)); n != 0 {
		t.Errorf("[FINDING-P1] 无 vcs 信息时误记 deploy %d 条", n)
	}
	if warn.Len() != 0 {
		t.Errorf("正常路径不应有 stderr 输出: %s", warn.String())
	}
}

// TestDestructive2DeployEffectWindowBoundaries 6 小时效果窗边界：窗内正对照
// 必须记录；恰好 6 小时、超 6 小时、exe mtime 在未来（任务书：按不记）。
func TestDestructive2DeployEffectWindowBoundaries(t *testing.T) {
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	fi, err := os.Stat(exePath)
	if err != nil {
		t.Fatalf("os.Stat(exe): %v", err)
	}
	mod := fi.ModTime()
	cases := []struct {
		name       string
		now        time.Time
		wantRecord bool
		finding    string
	}{
		{"窗内1小时_正对照", mod.Add(time.Hour), true, ""},
		{"恰好6小时边界_应不记", mod.Add(6 * time.Hour), false,
			"实现用 now.Sub(ModTime) > deployEffectWindow 判定，恰好 6 小时不满足 > 仍被记录（边界应为 >= 6h 不记）"},
		{"超过6小时1秒_应不记", mod.Add(6*time.Hour + time.Second), false, ""},
		{"exe修改时间在未来_应不记", mod.Add(-30 * time.Minute), false,
			"now 早于 exe mtime 时 now.Sub(ModTime) 为负，实现未拒绝负时差，仍按「刚部署」记录"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir, repo := d2LedgerRepo(t)
			sha, _, _, err := ledger.GitHead(repo, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			stubDeployedRevision(t, sha, false, true)
			var warn strings.Builder
			payload := runExecPayload(t, repo, "echo", []string{"hi"})
			recordLedgerCommit(payload, dataDir, &warn, tc.now)
			n := len(ledgerDeploys(t, dataDir, repo))
			if tc.wantRecord {
				if n != 1 {
					t.Errorf("[正对照失败] 窗内正对照应记 1 条 deploy，实得 %d（warn=%s）；后续边界判定不可信", n, warn.String())
				}
				return
			}
			if n != 0 {
				t.Errorf("[FINDING-P2] %s：deploys=%d 期望 0。%s。warn=%s", tc.name, n, tc.finding, warn.String())
			}
		})
	}
}

// TestDestructive2DeployEffectConcurrent 并发触发（4 goroutine）只产生一条
// deploy 事件，不 panic。
func TestDestructive2DeployEffectConcurrent(t *testing.T) {
	dataDir, repo := d2LedgerRepo(t)
	sha, _, _, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stubDeployedRevision(t, sha, true, true)
	payload := runExecPayload(t, repo, "echo", []string{"hi"})
	var wg sync.WaitGroup
	warns := make([]strings.Builder, 4)
	for i := range warns {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			recordLedgerCommit(payload, dataDir, &warns[i], time.Now())
		}(i)
	}
	wg.Wait()
	deploys := ledgerDeploys(t, dataDir, repo)
	if len(deploys) != 1 {
		t.Errorf("[FINDING-P1] 4 并发触发产生 %d 条 deploy 事件（期望 1）: %+v warns=%q", len(deploys), deploys, []string{warns[0].String(), warns[1].String(), warns[2].String(), warns[3].String()})
	}
	if len(deploys) >= 1 {
		if deploys[0].Ref != sha {
			t.Errorf("deploy ref=%s 期望 %s", deploys[0].Ref, sha)
		}
		if via, modified := d2DeployMeta(t, deploys[0]); via != "exe" || modified == nil || !*modified {
			t.Errorf("payload via=%q modified=%v 期望 exe/true: %q", via, modified, deploys[0].Payload)
		}
	}
}

// TestDestructive2DeployResponseGate 命令判定受响应 FAIL/ERROR 门控；效果
// 判定忽略响应（任务书：命令判定要求响应无失败字样，效果判定不看响应）。
func TestDestructive2DeployResponseGate(t *testing.T) {
	stubDeployedRevision(t, "", false, false)
	dataDir, repo := d2LedgerRepo(t)
	var warn strings.Builder
	for _, resp := range []string{"FAIL: deploy failed", "ERROR: boom", "exit code FAILED"} {
		recordLedgerCommit(budgetLedgerPayload(t, repo, `scripts/deploy-e.cmd`, resp), dataDir, &warn, time.Now())
	}
	if n := len(ledgerDeploys(t, dataDir, repo)); n != 0 {
		t.Errorf("[FINDING-P1] 命令判定响应含 FAIL/ERROR 仍记录 deploy（n=%d，期望 0）: %+v warn=%s", n, ledgerDeploys(t, dataDir, repo), warn.String())
	}
	// 观察：小写失败字样不触发门控（仅检查大写 FAIL/ERROR）
	d3, r3 := d2LedgerRepo(t)
	stubDeployedRevision(t, "", false, false)
	recordLedgerCommit(budgetLedgerPayload(t, r3, `scripts/deploy-e.cmd`, "error: failed"), d3, &warn, time.Now())
	if n := len(ledgerDeploys(t, d3, r3)); n != 0 {
		t.Logf("[OBS-P3] 命令判定失败响应门只匹配大写 FAIL/ERROR（ResponseSignalsFailure）；小写 \"error: failed\" 响应仍记 deploy（n=%d）。若上游工具用小写失败文案会误记；最小修正：ToUpper 后判定", n)
	}
	// 效果判定不看响应：Bash echo（非部署命令）+ response=ERROR/FAIL 仍应按 exe 记录
	d2, r2 := d2LedgerRepo(t)
	head, _, _, err := ledger.GitHead(r2, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stubDeployedRevision(t, head, false, true)
	recordLedgerCommit(budgetLedgerPayload(t, r2, "echo hi", "ERROR: something FAIL"), d2, &warn, time.Now())
	if n := len(ledgerDeploys(t, d2, r2)); n != 1 {
		t.Errorf("[FINDING-P1] 效果判定不应看响应（响应含 ERROR/FAIL 时仍应记 deploy），实得 %d 条", n)
	}
	// run_exec 形态效果判定同样不看响应
	d4, r4 := d2LedgerRepo(t)
	head4, _, _, err := ledger.GitHead(r4, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stubDeployedRevision(t, head4, false, true)
	recordLedgerCommit(d2RunExecPayloadAny(t, r4, map[string]any{"exe": "echo", "args": []string{"hi"}}, "FAIL"), d4, &warn, time.Now())
	if n := len(ledgerDeploys(t, d4, r4)); n != 1 {
		t.Errorf("[FINDING-P1] run_exec 效果判定不应看响应，实得 %d 条", n)
	}
}

// TestDestructive2DeployCommandE2E Bash 与 run_exec 输入的命令判定端到端：
// 负例一律不记，正例一律记 deploy:<HEAD>（via=cmd，无 modified）。
func TestDestructive2DeployCommandE2E(t *testing.T) {
	stubDeployedRevision(t, "", false, false)

	// Bash 负例（同一库逐个调用，均不得产生 deploy）
	dataDir, repo := d2LedgerRepo(t)
	var warn strings.Builder
	bashNeg := []string{
		`cat scripts/deploy-e.cmd`,
		`grep -n deploy scripts/*.sh`,
		`git log --grep deploy`,
		`zb ledger note REQ-001 "deploy-e.cmd 已跑"`,
		`echo deploy`,
		`python -c "print('deploy')"`,
		`ls deploy`,
		`cd deploy && make`,
	}
	for _, cmd := range bashNeg {
		before := len(ledgerDeploys(t, dataDir, repo))
		recordLedgerCommit(budgetLedgerPayload(t, repo, cmd, "ok"), dataDir, &warn, time.Now())
		if after := len(ledgerDeploys(t, dataDir, repo)); after != before {
			t.Errorf("[FINDING-P1] Bash 负例命令被误记 deploy: %q（deploy 事件 %d→%d）", cmd, before, after)
		}
	}

	// Bash 正例（逐个新夹具，避免同 HEAD dedup 掩盖）
	bashPos := []string{
		`cmd /c scripts\deploy-e.cmd`,
		`scripts/deploy-e.cmd`,
		`bash scripts/deploy.sh`,
		`python scripts/zb-release.py`,
		`make deploy`,
	}
	for _, cmd := range bashPos {
		d, r := d2LedgerRepo(t)
		head, _, _, err := ledger.GitHead(r, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		stubDeployedRevision(t, "", false, false)
		var w strings.Builder
		recordLedgerCommit(budgetLedgerPayload(t, r, cmd, "ok"), d, &w, time.Now())
		ds := ledgerDeploys(t, d, r)
		if len(ds) != 1 || ds[0].Ref != head {
			t.Errorf("[FINDING-P1] Bash 正例命令未正确记 deploy: cmd=%q deploys=%+v warn=%s", cmd, ds, w.String())
			continue
		}
		if via, modified := d2DeployMeta(t, ds[0]); via != "cmd" || modified != nil {
			t.Errorf("命令判定 payload 应 via=cmd 且无 modified: cmd=%q payload=%q", cmd, ds[0].Payload)
		}
	}

	// run_exec 正例
	type execCase struct {
		exe  string
		args []string
	}
	rePos := []execCase{
		{"cmd", []string{"/c", `scripts\deploy-e.cmd`}},
		{`F:\x\deploy-e.cmd`, []string{}},
		{"cmd.exe", []string{"/c", "deploy-e.cmd && echo done"}},
	}
	for _, c := range rePos {
		d, r := d2LedgerRepo(t)
		head, _, _, err := ledger.GitHead(r, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		stubDeployedRevision(t, "", false, false)
		var w strings.Builder
		args := c.args
		if args == nil {
			args = []string{}
		}
		recordLedgerCommit(runExecPayload(t, r, c.exe, args), d, &w, time.Now())
		ds := ledgerDeploys(t, d, r)
		if len(ds) != 1 || ds[0].Ref != head {
			t.Errorf("[FINDING-P1] run_exec 正例未记 deploy: exe=%q args=%q deploys=%+v warn=%s", c.exe, args, ds, w.String())
			continue
		}
		if via, modified := d2DeployMeta(t, ds[0]); via != "cmd" || modified != nil {
			t.Errorf("run_exec 命令判定 payload 应 via=cmd 且无 modified: exe=%q payload=%q", c.exe, ds[0].Payload)
		}
	}

	// run_exec 负例
	dNeg, rNeg := d2LedgerRepo(t)
	reNeg := []execCase{
		{"grep", []string{"-n", "deploy", "x"}},
		{"cat", []string{"scripts/deploy-e.cmd"}},
		{"echo", []string{"deploy"}},
		{"python", []string{"-c", "print('deploy')"}},
		{"ls", []string{"deploy"}},
		{"git", []string{"log", "--grep", "deploy"}},
		{"cd", []string{"deploy"}},
		{"make", []string{}},
	}
	for _, c := range reNeg {
		before := len(ledgerDeploys(t, dNeg, rNeg))
		recordLedgerCommit(runExecPayload(t, rNeg, c.exe, c.args), dNeg, &warn, time.Now())
		if after := len(ledgerDeploys(t, dNeg, rNeg)); after != before {
			t.Errorf("[FINDING-P1] run_exec 负例被误记 deploy: exe=%q args=%q（%d→%d）", c.exe, c.args, before, after)
		}
	}

	// run_exec 畸形输入 fail-open：不 panic、不误记
	dBad, rBad := d2LedgerRepo(t)
	malformed := []map[string]any{
		{"exe": "cmd", "args": "not-an-array"},
		{"exe": "cmd", "args": []int{1, 2}},
		{"exe": "", "args": []string{"deploy"}},
		{"exe": "cmd"},
		{"exe": "cmd", "args": nil},
	}
	for _, ti := range malformed {
		before := len(ledgerDeploys(t, dBad, rBad))
		recordLedgerCommit(d2RunExecPayloadAny(t, rBad, ti, "ok"), dBad, &warn, time.Now())
		if after := len(ledgerDeploys(t, dBad, rBad)); after != before {
			t.Errorf("[FINDING-P2] run_exec 畸形输入被误记 deploy: %v（%d→%d）", ti, before, after)
		}
	}
}

// TestDestructive2DeployEffectModifiedReadText vcs.modified=true 的部署事件
// 落库后读层正文带「含未提交改动」，且挂到对应功能点变化记录。
func TestDestructive2DeployEffectModifiedReadText(t *testing.T) {
	dataDir, repo := d2LedgerRepo(t)
	head, _, _, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st, err := ledger.Open(dataDir, repo)
	if err != nil {
		t.Fatalf("Open ledger: %v", err)
	}
	if rid, err := st.AddReq("部署需求", "用户", "doing", "", ""); err != nil || rid != "REQ-001" {
		st.Close()
		t.Fatalf("AddReq: rid=%q err=%v", rid, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	stubDeployedRevision(t, head, true, true)
	var warn strings.Builder
	recordLedgerCommit(runExecPayload(t, repo, "echo", []string{"hi"}), dataDir, &warn, time.Now())
	deploys := ledgerDeploys(t, dataDir, repo)
	if len(deploys) != 1 {
		t.Fatalf("应记 1 条 deploy，实得 %d（warn=%s）", len(deploys), warn.String())
	}
	detail, err := ledger.ReadTraceReqDetail(ledger.DBPath(dataDir, repo), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	want := "部署：程序构建自 " + head[:7] + "（含未提交改动）"
	found := false
	for _, ch := range detail.Changes {
		if ch.Kind == "deploy" && ch.Text == want {
			found = true
		}
	}
	if !found {
		t.Errorf("[FINDING-P1] modified=true 部署未在读层正文显示「含未提交改动」: want=%q changes=%+v", want, detail.Changes)
	}
}
