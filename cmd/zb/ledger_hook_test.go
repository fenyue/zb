package main

// 台账 hook 面测试（2026-11-16 REQ-001）：PostToolUse 第四源 commit/deploy
// 自动入库（真 git 临时仓+payload 注入）、300s 时效窗外丢弃、Stop 缺口
// block 出口+节流。测试零真实环境：--data 指假根，--db 指不存在路径
// （deliveryguard fail-open 静默）。

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// gitIn 临时仓 git 助手（env 注入 GIT_*_DATE 供时效窗用例回填）。
func gitIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newLedgerGitRepo 假根+台账库+git 仓（一笔已入账提交）。
func newLedgerGitRepo(t *testing.T, session string) (dataDir, repo string) {
	t.Helper()
	dataDir = t.TempDir()
	repo = t.TempDir()
	gitIn(t, repo, nil, "init", "-q")
	gitIn(t, repo, nil, "config", "user.email", "t@t")
	gitIn(t, repo, nil, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", ".")
	gitIn(t, repo, nil, "commit", "-q", "-m", "first")
	st, err := ledger.Open(dataDir, repo)
	if err != nil {
		t.Fatal(err)
	}
	sha, ct, subj, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCommit(sha, ct, subj, session, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir, repo
}

// ledgerEventKinds 读项目库全部事件 kind 序列（测试断言面）。
func ledgerEventKinds(t *testing.T, dataDir, repo string) []string {
	t.Helper()
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func TestPostToolLedgerCommitHook(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-h")
	// 第二笔提交不入账，经 posttool payload 自动入库
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", ".")
	gitIn(t, repo, nil, "commit", "-q", "-m", "second")
	payload := `{"tool_name":"Bash","session_id":"sess-h","cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) +
		`","tool_input":{"command":"git commit -m second"},"tool_response":"[main abc1234] second"}`
	var out strings.Builder
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttoolRun code=%d out=%s", code, out.String())
	}
	kinds := ledgerEventKinds(t, dataDir, repo)
	n := 0
	for _, k := range kinds {
		if k == "commit" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("commit 事件应 +1（共 2），实得 %d（%v）", n, kinds)
	}
	// 同 payload 重放：dedup 收敛不重复
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("重放 code=%d", code)
	}
	kinds = ledgerEventKinds(t, dataDir, repo)
	if len(kinds) != 2 {
		t.Fatalf("重放应 dedup，实得 %v", kinds)
	}
	// 非 commit 命令（裸子串防线）与无台账库 cwd：零新增
	noise := `{"tool_name":"Bash","session_id":"sess-h","cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) +
		`","tool_input":{"command":"echo git commit"},"tool_response":"git commit"}`
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(noise), &out); code != 0 {
		t.Fatalf("noise code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir, repo); len(kinds) != 2 {
		t.Fatalf("裸子串不应入库: %v", kinds)
	}
}

func TestPostToolLedgerCommitWindowOut(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-w")
	// 10 分钟前回填提交：时效窗（300s）外=非本次产物，丢弃
	if err := os.WriteFile(filepath.Join(repo, "c.txt"), []byte("3"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", ".")
	old := time.Now().Add(-10 * time.Minute).Format("2006-01-02 15:04:05 -0700")
	gitIn(t, repo, []string{"GIT_COMMITTER_DATE=" + old, "GIT_AUTHOR_DATE=" + old}, "commit", "-q", "-m", "old")
	payload := `{"tool_name":"Bash","session_id":"sess-w","cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) +
		`","tool_input":{"command":"git commit -m old"},"tool_response":"ok"}`
	var out strings.Builder
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir, repo); len(kinds) != 1 {
		t.Fatalf("时效窗外提交应丢弃（仅首笔 commit），实得 %v", kinds)
	}
}

func TestPostToolLedgerDeployHook(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-d")
	mk := func(resp string) string {
		return `{"tool_name":"Bash","session_id":"sess-d","cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) +
			`","tool_input":{"command":"bash scripts/deploy-e.cmd"},"tool_response":"` + resp + `"}`
	}
	var out strings.Builder
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(mk("deploy done 8 PASS")), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir, repo); len(kinds) != 2 {
		t.Fatalf("deploy 应入 1 行，实得 %v", kinds)
	}
	// 同 HEAD 重复部署收敛（dedup deploy:<sha>）
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(mk("deploy again")), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	// FAIL 响应不记
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(mk("deploy FAILED: ERROR")), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir, repo); len(kinds) != 2 {
		t.Fatalf("重复 deploy 应收敛且 FAIL 不记，实得 %v", kinds)
	}
}

func TestHookStopLedgerGapBlock(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-gap")
	// 第二笔提交不入账 → 缺口 1
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", ".")
	gitIn(t, repo, nil, "commit", "-q", "-m", "second")
	args := []string{"--data", dataDir, "--db", filepath.Join(t.TempDir(), "none.db")}
	stdin := `{"cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) + `","session_id":"sess-gap"}`

	// ①缺口 → block 且文案含台账缺口提醒
	var out strings.Builder
	if code := hookStopRun(args, strings.NewReader(stdin), &out, nil); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if !strings.Contains(out.String(), `"decision":"block"`) || !strings.Contains(out.String(), "台账缺口提醒") {
		t.Fatalf("应 block+提醒，实得 %s", out.String())
	}
	// ②紧接第二次（30min 窗内）→ 节流静默
	var out2 strings.Builder
	if code := hookStopRun(args, strings.NewReader(stdin), &out2, nil); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if strings.Contains(out2.String(), "decision") {
		t.Fatalf("窗内应节流静默，实得 %s", out2.String())
	}
	// ③无台账库的项目 → 静默
	stdinNoLedger := `{"cwd":"` + strings.ReplaceAll(t.TempDir(), `\`, `\\`) + `","session_id":"sess-x"}`
	var out3 strings.Builder
	if code := hookStopRun(args, strings.NewReader(stdinNoLedger), &out3, nil); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if strings.Contains(out3.String(), "decision") {
		t.Fatalf("无台账库应静默，实得 %s", out3.String())
	}
	// ④熔断（stop_hook_active）→ 台账提醒也不出
	stdinFuse := `{"cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) + `","session_id":"sess-gap","stop_hook_active":true}`
	var out4 strings.Builder
	if code := hookStopRun(args, strings.NewReader(stdinFuse), &out4, nil); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if strings.Contains(out4.String(), "decision") {
		t.Fatalf("熔断态应静默，实得 %s", out4.String())
	}
}

// TestRecordLedgerCommitChainedBackfill 链式多 commit 回填：一次 Bash 连打
// 两笔 git commit 时旧逻辑只记 HEAD -1 漏中间笔（2026-11-24 夜批 248cf6f
// 缺口根因回归）——窗口内逐笔入账；窗外旧提交不回填（裁决 6）。
func TestRecordLedgerCommitChainedBackfill(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-chain")
	// 窗外旧提交（committer date 回填 2026-01-01，必在 300s 窗外）
	gitIn(t, repo, []string{
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00 +0000",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00 +0000",
	}, "commit", "--allow-empty", "-q", "-m", "old-out-of-window")
	oldSha := strings.TrimSpace(gitIn(t, repo, nil, "rev-parse", "HEAD"))
	// 链式新鲜第二笔（HEAD）
	gitIn(t, repo, nil, "commit", "--allow-empty", "-q", "-m", "fresh-head")
	headSha := strings.TrimSpace(gitIn(t, repo, nil, "rev-parse", "HEAD"))
	payload := `{"tool_name":"Bash","session_id":"sess-chain","cwd":"` +
		strings.ReplaceAll(repo, `\`, `/`) + `","tool_input":{"command":"git add -A && git commit -m x && git commit -m y"}}`
	var warn strings.Builder
	recordLedgerCommit([]byte(payload), dataDir, &warn, time.Now())
	if warn.Len() != 0 {
		t.Fatalf("warn 应空（fail-open 不触发）: %s", warn.String())
	}
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	for _, e := range evs {
		if e.Kind == "commit" {
			refs[e.Ref] = true
		}
	}
	if !refs[headSha] {
		t.Fatalf("链式新鲜 HEAD 笔应入账: %v", refs)
	}
	if refs[oldSha] {
		t.Fatalf("窗外旧提交不得回填（裁决 6）: %v", refs)
	}
}
