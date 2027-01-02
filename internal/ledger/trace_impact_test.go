package ledger

// 改动影响面引擎测试（2027-01-02 REQ-036）：
//   - TestTraceImpact：影响点推导/展开/指纹/受影响判定；
//   - TestTraceGateFreshness：回归门按用例新鲜度判定（无关改动放行、影响改动
//     拒、未映射保守、fail-open）；
//   - TestTraceImpactMigration：v7 迁移（v6→v7 加列且旧数据保留、新库带列、
//     二次 Open 幂等）。
// 假根零真实环境：临时 git 仓库 + t.TempDir。

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// impactGit 在临时仓库执行 git（失败即 Fatal）。
func impactGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// impactNewRepo 临时 git 仓库夹具：module example.com/demo，含
// internal/ledger（依赖 internal/util）、cmd/app、docs、scripts、AGENTS.md。
func impactNewRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过影响面测试")
	}
	repo := t.TempDir()
	files := map[string]string{
		"go.mod":                    "module example.com/demo\n\ngo 1.20\n",
		"go.sum":                    "",
		"internal/util/util.go":     "package util\n\nfunc Add(a, b int) int { return a + b }\n",
		"internal/ledger/ledger.go": "package ledger\n\nimport \"example.com/demo/internal/util\"\n\nfunc Sum(a, b int) int { return util.Add(a, b) }\n",
		"cmd/app/main.go":           "package main\n\nimport \"example.com/demo/internal/ledger\"\n\nfunc main() { _ = ledger.Sum(1, 2) }\n",
		"docs/readme.md":            "# demo\n",
		"scripts/test.sh":           "#!/usr/bin/env bash\necho ok\n",
		"AGENTS.md":                 "# agents\n",
		"work.txt":                  "0\n",
		// 嵌套独立模块目录（自带 go.mod，真环境对应 tools/vmagent/winvm/tools、probe）：
		// 不得让主模块的 Go 包影响面展开/指纹计算失败
		"tools/vmagent/winvm/tools/go.mod":  "module example.com/nestedtools\n\ngo 1.20\n",
		"tools/vmagent/winvm/tools/tool.go": "package tools\n\nfunc Name() string { return \"tools\" }\n",
		"probe/go.mod":                      "module example.com/probe\n\ngo 1.20\n",
		"probe/probe.go":                    "package main\n\nfunc main() {}\n",
		"assets/logo.svg":                   "<svg></svg>\n",
	}
	for rel, content := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	impactGit(t, repo, "init", "-q")
	impactGit(t, repo, "config", "user.email", "impact-test@example.com")
	impactGit(t, repo, "config", "user.name", "impact-test")
	impactGit(t, repo, "config", "commit.gpgsign", "false")
	impactGit(t, repo, "add", "-A")
	impactGit(t, repo, "commit", "-q", "-m", "init")
	return repo
}

func impactWrite(t *testing.T, repo, rel, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func containsPath(files []string, suffix string) bool {
	for _, f := range files {
		if strings.HasSuffix(filepath.ToSlash(f), suffix) {
			return true
		}
	}
	return false
}

// resetImpactFileHashes 只清文件内容哈希缓存（测试改文件内容后重算指纹用；
// 保留 go list/ls-files 缓存以贴近生产单进程内复用行为）。
func resetImpactFileHashes() {
	impactCacheMu.Lock()
	impactFileHashM = map[string]string{}
	impactCacheMu.Unlock()
}

// TestTraceImpact 影响点推导/展开/指纹/受影响判定。
func TestTraceImpact(t *testing.T) {
	t.Setenv("GOWORK", "off")
	// 隔离本机 go-build 缓存（并发/杀软占用时 go list 读缓存会偶发 Access denied）
	t.Setenv("GOCACHE", t.TempDir())
	ResetImpactCache()
	t.Cleanup(ResetImpactCache)
	repo := impactNewRepo(t)

	// 1) 显式 impact 规范化：逗号/换行分隔、trim、去重
	got := EffectiveImpact("", "internal/ledger/**\nscripts/test.sh, ./internal/ledger, internal/ledger/**")
	want := []string{"internal/ledger/**", "scripts/test.sh", "./internal/ledger"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("显式 impact 规范化=%v 期望 %v", got, want)
	}
	// 2) cmd 推导：go test 包参数
	if got := EffectiveImpact("go test ./internal/ledger -run '^TestX$' -count=1", ""); len(got) != 1 || got[0] != "./internal/ledger" {
		t.Fatalf("go test 包推导=%v 期望 [./internal/ledger]", got)
	}
	if got := EffectiveImpact("GOWORK=off go test ./internal/ledger ./cmd/app -count=1", ""); len(got) != 2 {
		t.Fatalf("多包推导=%v 期望 2 个", got)
	}
	// 3) cmd 推导：已跟踪文件与 glob
	if got := EffectiveImpactAt(repo, "bash scripts/test.sh --check AGENTS.md", ""); strings.Join(got, "|") != "scripts/test.sh|AGENTS.md" {
		t.Fatalf("文件 token 推导=%v 期望 [scripts/test.sh AGENTS.md]", got)
	}
	if got := EffectiveImpactAt(repo, "grep -q foo internal/ledger/*.go", ""); len(got) != 1 || got[0] != "internal/ledger/*.go" {
		t.Fatalf("glob token 推导=%v 期望 [internal/ledger/*.go]", got)
	}
	// 4) 推不出：普通命令/绝对路径/.. 路径/tmp 路径 → 未映射（空）
	for _, cmd := range []string{
		"echo hi",
		"cat /etc/passwd",
		"bash tmp/probe.sh",
		"grep foo ../outside.md",
		"cat C:/Windows/win.ini",
	} {
		if got := EffectiveImpactAt(repo, cmd, ""); len(got) != 0 {
			t.Fatalf("cmd %q 应未映射，实得 %v", cmd, got)
		}
	}

	// 5) ImpactFiles：Go 包 → 包 + .Deps 传递依赖闭包 + go.mod/go.sum
	files, err := ImpactFiles(repo, []string{"./internal/ledger"})
	if err != nil {
		t.Fatalf("ImpactFiles 包: %v", err)
	}
	if !containsPath(files, "internal/ledger/ledger.go") || !containsPath(files, "internal/util/util.go") {
		t.Fatalf("包展开缺自身/依赖闭包文件: %v", files)
	}
	if !containsPath(files, "go.mod") || !containsPath(files, "go.sum") {
		t.Fatalf("包展开缺 go.mod/go.sum: %v", files)
	}
	if containsPath(files, "cmd/app/main.go") || containsPath(files, "docs/readme.md") {
		t.Fatalf("包展开不应含无关文件: %v", files)
	}
	// 模块路径形态等价
	files2, err := ImpactFiles(repo, []string{"example.com/demo/internal/ledger"})
	if err != nil || len(files2) != len(files) {
		t.Fatalf("模块路径影响点展开不一致: len=%d err=%v", len(files2), err)
	}
	// glob 文件条目
	files3, err := ImpactFiles(repo, []string{"docs/**"})
	if err != nil || !containsPath(files3, "docs/readme.md") || len(files3) != 1 {
		t.Fatalf("glob 展开不对: %v err=%v", files3, err)
	}
	files4, err := ImpactFiles(repo, []string{"scripts/test.sh"})
	if err != nil || !containsPath(files4, "scripts/test.sh") || len(files4) != 1 {
		t.Fatalf("文件条目展开不对: %v err=%v", files4, err)
	}
	// 包条目尾斜杠 / 带 /... 形态都能展开到依赖闭包
	filesTrail, err := ImpactFiles(repo, []string{"./internal/ledger/"})
	if err != nil || !containsPath(filesTrail, "internal/ledger/ledger.go") || !containsPath(filesTrail, "internal/util/util.go") {
		t.Fatalf("尾斜杠包条目展开不对: %v err=%v", filesTrail, err)
	}
	filesPkgAll, err := ImpactFiles(repo, []string{"./internal/ledger/..."})
	if err != nil || !containsPath(filesPkgAll, "internal/ledger/ledger.go") || !containsPath(filesPkgAll, "internal/util/util.go") {
		t.Fatalf("包/...条目展开不对: %v err=%v", filesPkgAll, err)
	}

	// 6) TestInputFingerprint：改影响文件变、改无关文件不变、未映射改任意文件变
	t1 := TestCase{ID: "TC-001", Kind: TestKindAuto, Cmd: "echo ok", Expect: "rc=0", Impact: "internal/ledger/**"}
	fp1, err := TestInputFingerprint(repo, t1)
	if err != nil {
		t.Fatalf("TestInputFingerprint: %v", err)
	}
	impactWrite(t, repo, "docs/readme.md", "# demo changed\n")
	fp2, err := TestInputFingerprint(repo, t1)
	if err != nil || fp2 != fp1 {
		t.Fatalf("改无关文件指纹不应变: fp1=%s fp2=%s err=%v", fp1, fp2, err)
	}
	impactWrite(t, repo, "internal/ledger/ledger.go", "package ledger\n\nimport \"example.com/demo/internal/util\"\n\nfunc Sum(a, b int) int { return util.Add(a, b) + 0 }\n")
	resetImpactFileHashes()
	fp3, err := TestInputFingerprint(repo, t1)
	if err != nil || fp3 == fp1 {
		t.Fatalf("改影响文件指纹应变化: fp1=%s fp3=%s err=%v", fp1, fp3, err)
	}
	t1Changed := t1
	t1Changed.Expect = "rc=1"
	fp4, _ := TestInputFingerprint(repo, t1Changed)
	if fp4 == fp3 {
		t.Fatalf("定义变化（expect）指纹应变化: %s", fp4)
	}
	// 包条目（从 cmd 推导）：改依赖闭包文件也变
	tPkg := TestCase{ID: "TC-002", Kind: TestKindAuto, Cmd: "go test ./internal/ledger -count=1", Expect: "rc=0"}
	fpP1, err := TestInputFingerprint(repo, tPkg)
	if err != nil {
		t.Fatalf("包条目指纹: %v", err)
	}
	impactWrite(t, repo, "internal/util/util.go", "package util\n\nfunc Add(a, b int) int { return a + b + 0 }\n")
	resetImpactFileHashes()
	fpP2, err := TestInputFingerprint(repo, tPkg)
	if err != nil || fpP2 == fpP1 {
		t.Fatalf("改依赖闭包文件指纹应变化: fpP1=%s fpP2=%s err=%v", fpP1, fpP2, err)
	}
	impactWrite(t, repo, "cmd/app/main.go", "package main\n\nimport \"example.com/demo/internal/ledger\"\n\nfunc main() { _ = ledger.Sum(2, 3) }\n")
	resetImpactFileHashes()
	fpP3, _ := TestInputFingerprint(repo, tPkg)
	if fpP3 != fpP2 {
		t.Fatalf("改闭包外文件包指纹不应变: fpP2=%s fpP3=%s", fpP2, fpP3)
	}
	// 未映射：改任意工作区文件都变（保守）
	tUnmapped := TestCase{ID: "TC-003", Kind: TestKindAuto, Cmd: "echo hi", Expect: "rc=0"}
	fpU1, err := TestInputFingerprint(repo, tUnmapped)
	if err != nil {
		t.Fatalf("未映射指纹: %v", err)
	}
	impactWrite(t, repo, "docs/readme.md", "# demo changed again\n")
	fpU2, err := TestInputFingerprint(repo, tUnmapped)
	if err != nil || fpU2 == fpU1 {
		t.Fatalf("未映射改任意文件指纹应变化: fpU1=%s fpU2=%s err=%v", fpU1, fpU2, err)
	}
	// 工作树指纹不含 HEAD sha：提交无关文件（工作区干净）指纹不变
	cleanRepo := impactNewRepo(t)
	ResetImpactCache()
	w1, err := WorktreeFingerprint(cleanRepo)
	if err != nil {
		t.Fatalf("WorktreeFingerprint: %v", err)
	}
	impactWrite(t, cleanRepo, "docs/new.md", "new\n")
	impactGit(t, cleanRepo, "add", "-A")
	impactGit(t, cleanRepo, "commit", "-q", "-m", "docs")
	w2, err := WorktreeFingerprint(cleanRepo)
	if err != nil || w2 != w1 {
		t.Fatalf("HEAD 变化但工作区干净时工作树指纹不应变: w1=%s w2=%s err=%v", w1, w2, err)
	}

	// 7) AffectedTests：未通过/未记录/输入变化 → 受影响；manual 不参与
	curFP, _ := TestInputFingerprint(repo, t1)
	tests := []TestCase{
		{ID: "TC-001", Kind: TestKindAuto, Cmd: t1.Cmd, Expect: t1.Expect, Impact: t1.Impact, Status: TestStatusPass, InputFP: curFP},
		{ID: "TC-002", Kind: TestKindAuto, Cmd: "echo ok", Expect: "rc=0", Impact: "docs/**", Status: TestStatusPending},
		{ID: "TC-003", Kind: TestKindAuto, Cmd: "echo ok", Expect: "rc=0", Impact: "docs/**", Status: TestStatusPass, InputFP: "stale-fp"},
		{ID: "TC-004", Kind: TestKindAuto, Cmd: "echo ok", Expect: "rc=0", Impact: "docs/**", Status: TestStatusPass, InputFP: ""},
		{ID: "TC-005", Kind: TestKindManual, Status: TestStatusPending},
	}
	affected, reasons, aerr := AffectedTests(repo, tests)
	if aerr != nil {
		t.Fatalf("AffectedTests: %v", aerr)
	}
	ids := make([]string, 0, len(affected))
	for _, a := range affected {
		ids = append(ids, a.ID)
	}
	if strings.Join(ids, ",") != "TC-002,TC-003,TC-004" {
		t.Fatalf("受影响用例=%v 期望 [TC-002 TC-003 TC-004]", ids)
	}
	if reasons["TC-002"] != "未通过" || reasons["TC-003"] != "输入变化" || reasons["TC-004"] != "未记录" {
		t.Fatalf("受影响原因不对: %v", reasons)
	}

	// 8) ChangedFiles：已跟踪改动 + 未跟踪文件
	impactWrite(t, repo, "untracked-new.txt", "new\n")
	cf, cerr := ChangedFiles(repo)
	if cerr != nil {
		t.Fatalf("ChangedFiles: %v", cerr)
	}
	joined := strings.Join(cf, "|")
	if !strings.Contains(joined, "docs/readme.md") || !strings.Contains(joined, "untracked-new.txt") {
		t.Fatalf("ChangedFiles 缺改动点: %v", cf)
	}

	// 9) 回归（真环境）：仓库含嵌套独立模块目录（自带 go.mod 的 tools/probe）+
	// 非 Go 目录时，Go 包用例指纹不报错且含依赖闭包（改依赖变、改无关不变）
	ResetImpactCache()
	regRepo := impactNewRepo(t)
	tReg := TestCase{ID: "TC-REG", Kind: TestKindAuto, Cmd: "go test ./internal/ledger/ -run X", Expect: "rc=0"}
	fpReg1, regErr := TestInputFingerprint(regRepo, tReg)
	if regErr != nil || strings.TrimSpace(fpReg1) == "" {
		t.Fatalf("嵌套模块目录不应打挂 Go 包指纹: fp=%q err=%v", fpReg1, regErr)
	}
	impactWrite(t, regRepo, "internal/util/util.go", "package util\n\nfunc Add(a, b int) int { return a + b + 1 }\n")
	resetImpactFileHashes()
	fpReg2, regErr := TestInputFingerprint(regRepo, tReg)
	if regErr != nil || fpReg2 == fpReg1 {
		t.Fatalf("改依赖包文件指纹应变化: fp1=%s fp2=%s err=%v", fpReg1, fpReg2, regErr)
	}
	impactWrite(t, regRepo, "docs/readme.md", "# unrelated\n")
	impactWrite(t, regRepo, "tools/vmagent/winvm/tools/tool.go", "package tools\n\nfunc Name() string { return \"tools2\" }\n")
	resetImpactFileHashes()
	fpReg3, regErr := TestInputFingerprint(regRepo, tReg)
	if regErr != nil || fpReg3 != fpReg2 {
		t.Fatalf("改无关/嵌套模块文件指纹不应变化: fp2=%s fp3=%s err=%v", fpReg2, fpReg3, regErr)
	}

	// 10) union 预加载缓存：PreloadGoList 一次并集 go list，指纹/受影响结果与
	// 不预加载一致；改依赖包文件指纹仍变化（命中 union 缓存）
	unionRepo := impactNewRepo(t)
	ResetImpactCache()
	tUA := TestCase{ID: "TC-UA", Kind: TestKindAuto, Cmd: "go test ./internal/ledger -count=1", Expect: "rc=0"}
	tUB := TestCase{ID: "TC-UB", Kind: TestKindAuto, Cmd: "echo ok", Expect: "rc=0", Impact: "./cmd/app"}
	fpUA1, err := TestInputFingerprint(unionRepo, tUA)
	if err != nil {
		t.Fatalf("baseline fp A: %v", err)
	}
	fpUB1, err := TestInputFingerprint(unionRepo, tUB)
	if err != nil {
		t.Fatalf("baseline fp B: %v", err)
	}
	ResetImpactCache()
	unionTests := []TestCase{tUA, tUB}
	PreloadGoList(unionRepo, unionTests)
	absUnion, _ := filepath.Abs(unionRepo)
	impactCacheMu.Lock()
	u, hasUnion := impactGoListUnionM[absUnion]
	impactCacheMu.Unlock()
	if !hasUnion || !u.patterns["./internal/ledger"] || !u.patterns["./cmd/app"] {
		t.Fatalf("PreloadGoList 未写入并集缓存: ok=%v patterns=%v", hasUnion, u.patterns)
	}
	fpUA2, err := TestInputFingerprint(unionRepo, tUA)
	if err != nil || fpUA2 != fpUA1 {
		t.Fatalf("预加载后指纹应与未预加载一致 A: %s vs %s err=%v", fpUA1, fpUA2, err)
	}
	fpUB2, err := TestInputFingerprint(unionRepo, tUB)
	if err != nil || fpUB2 != fpUB1 {
		t.Fatalf("预加载后指纹应与未预加载一致 B: %s vs %s err=%v", fpUB1, fpUB2, err)
	}
	unionTests[0].Status, unionTests[0].InputFP = TestStatusPass, fpUA2
	unionTests[1].Status, unionTests[1].InputFP = TestStatusPass, fpUB2
	if aff, _, aerr := AffectedTests(unionRepo, unionTests); aerr != nil || len(aff) != 0 {
		t.Fatalf("预加载后全部新鲜应无受影响: affected=%v err=%v", aff, aerr)
	}
	impactWrite(t, unionRepo, "internal/util/util.go", "package util\n\nfunc Add(a, b int) int { return a + b + 7 }\n")
	resetImpactFileHashes()
	fpUA3, err := TestInputFingerprint(unionRepo, tUA)
	if err != nil || fpUA3 == fpUA2 {
		t.Fatalf("union 缓存命中时改依赖包文件指纹应变化: %s vs %s err=%v", fpUA2, fpUA3, err)
	}
	fpUB3, err := TestInputFingerprint(unionRepo, tUB)
	if err != nil || fpUB3 == fpUB2 {
		t.Fatalf("union 缓存命中时依赖包改动应影响依赖方指纹 B: %s vs %s err=%v", fpUB2, fpUB3, err)
	}
	aff, reasons, aerr := AffectedTests(unionRepo, unionTests)
	if aerr != nil || len(aff) != 2 {
		t.Fatalf("依赖改动后应两条受影响: affected=%v reasons=%v err=%v", aff, reasons, aerr)
	}
	for _, id := range []string{"TC-UA", "TC-UB"} {
		if reasons[id] != "输入变化" {
			t.Fatalf("%s 原因应为输入变化，实得 %q", id, reasons[id])
		}
	}
}

// recordPass 记录一条用例通过结果（带当前输入指纹）。
func recordPass(t *testing.T, st *Store, tc TestCase, commit string) {
	t.Helper()
	fp, err := TestInputFingerprint(st.Root(), tc)
	if err != nil {
		t.Fatalf("TestInputFingerprint(%s): %v", tc.ID, err)
	}
	if err := st.RecordTestRun(&TestRun{
		Commit: commit, Scope: RunScopeAffected, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tc.ID, ReqID: tc.ReqID, Status: TestStatusPass, RC: 0, InputFP: fp}},
	}); err != nil {
		t.Fatalf("RecordTestRun(%s): %v", tc.ID, err)
	}
}

// TestTraceGateFreshness 回归门按用例新鲜度判定。
func TestTraceGateFreshness(t *testing.T) {
	t.Setenv("GOWORK", "off")
	ResetImpactCache()
	t.Cleanup(ResetImpactCache)

	t.Run("映射用例_无关改动放行_影响改动拒", func(t *testing.T) {
		repo := impactNewRepo(t)
		st, err := Open(t.TempDir(), repo)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		rid, _ := st.AddReq("门", "", "", "", "")
		tid, err := st.AddTest(rid, "映射用例", "auto", "echo ok", "rc=0")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpdateTest(tid, TestUpdate{Impact: "work.txt", HasImpact: true}); err != nil {
			t.Fatal(err)
		}
		// 未跑 → 拒
		enforced, ok, reason := st.TraceGateVerdict(repo)
		if !enforced || ok || !strings.Contains(reason, "需重跑") || !strings.Contains(reason, "zb trace run") {
			t.Fatalf("未跑应拒: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
		tc, _ := st.GetTest(tid)
		recordPass(t, st, *tc, "abc1234")
		if enforced, ok, reason = st.TraceGateVerdict(repo); !enforced || !ok {
			t.Fatalf("通过且输入未变应放行: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
		// 无关文件改动 → 放行
		impactWrite(t, repo, "docs/readme.md", "# changed unrelated\n")
		resetImpactFileHashes()
		if enforced, ok, reason = st.TraceGateVerdict(repo); !enforced || !ok {
			t.Fatalf("无关改动应放行: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
		// 影响文件改动 → 拒（输入变化）
		impactWrite(t, repo, "work.txt", "1\n")
		resetImpactFileHashes()
		enforced, ok, reason = st.TraceGateVerdict(repo)
		if !enforced || ok || !strings.Contains(reason, tid) || !strings.Contains(reason, "输入变化") {
			t.Fatalf("影响改动应拒: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
		// 重跑通过后放行
		recordPass(t, st, *tc, "abc1235")
		if enforced, ok, reason = st.TraceGateVerdict(repo); !enforced || !ok {
			t.Fatalf("重跑通过后应放行: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
		// 失败状态 → 拒（未通过）
		if err := st.RecordTestRun(&TestRun{
			Commit: "abc1235", Scope: RunScopeAffected, Trigger: TriggerCLI, Total: 1, Fail: 1,
			Results: []TestResult{{TestID: tid, ReqID: rid, Status: TestStatusFail, RC: 1}},
		}); err != nil {
			t.Fatal(err)
		}
		enforced, ok, reason = st.TraceGateVerdict(repo)
		if !enforced || ok || !strings.Contains(reason, "未通过") {
			t.Fatalf("失败状态应拒: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
	})

	t.Run("未映射_工作树任何改动都拒", func(t *testing.T) {
		repo := impactNewRepo(t)
		st, err := Open(t.TempDir(), repo)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		rid, _ := st.AddReq("门", "", "", "", "")
		tid, err := st.AddTest(rid, "未映射", "auto", "echo hi", "rc=0")
		if err != nil {
			t.Fatal(err)
		}
		tc, _ := st.GetTest(tid)
		recordPass(t, st, *tc, "abc1234")
		if enforced, ok, reason := st.TraceGateVerdict(repo); !enforced || !ok {
			t.Fatalf("未映射通过且工作树未变应放行: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
		impactWrite(t, repo, "docs/readme.md", "# unrelated change\n")
		enforced, ok, reason := st.TraceGateVerdict(repo)
		if !enforced || ok || !strings.Contains(reason, "输入变化") {
			t.Fatalf("未映射工作树改动应拒: enforced=%v ok=%v reason=%q", enforced, ok, reason)
		}
	})

	t.Run("无auto用例不适用_非git目录fail-open", func(t *testing.T) {
		st, _, root := newTestStore(t)
		rid, _ := st.AddReq("门", "", "", "", "")
		_, _ = st.AddTest(rid, "人工", "manual", "", "")
		if enforced, ok, _ := st.TraceGateVerdict(root); enforced || !ok {
			t.Fatalf("无 auto 用例应不适用: enforced=%v ok=%v", enforced, ok)
		}
		// 非 git 目录 + 映射影响点：指纹计算失败 → fail-open（不误拦）
		_, _ = st.AddTest(rid, "auto", "auto", "echo ok", "rc=0")
		tests, _ := st.ListTests("")
		last := tests[len(tests)-1]
		_, _ = st.UpdateTest(last.ID, TestUpdate{Impact: "work.txt", HasImpact: true})
		if err := st.RecordTestRun(&TestRun{
			Scope: RunScopeAffected, Trigger: TriggerCLI, Total: 1, Pass: 1,
			Results: []TestResult{{TestID: last.ID, ReqID: rid, Status: TestStatusPass, InputFP: "fp"}},
		}); err != nil {
			t.Fatal(err)
		}
		enforced, ok, _ := st.TraceGateVerdict(root)
		if enforced && !ok {
			t.Fatal("git 异常时回归门应 fail-open 放行")
		}
	})
}

// TestTraceImpactMigration v6 旧库→v7 加列且旧数据保留；新库带列；二次 Open 幂等。
func TestTraceImpactMigration(t *testing.T) {
	// v6 旧库夹具：v5DDL + v6 test_runs/test_results（无新列）
	v6DDL := v5DDL + `
CREATE TABLE test_runs (
  id TEXT PRIMARY KEY, ts TEXT NOT NULL, "commit" TEXT NOT NULL DEFAULT '',
  scope TEXT NOT NULL DEFAULT 'full', scope_id TEXT NOT NULL DEFAULT '',
  trigger TEXT NOT NULL DEFAULT 'cli', total INTEGER NOT NULL DEFAULT 0,
  pass INTEGER NOT NULL DEFAULT 0, fail INTEGER NOT NULL DEFAULT 0,
  skipped INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
  fingerprint TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE test_results (
  run_id TEXT NOT NULL, test_id TEXT NOT NULL, req_id TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL, rc INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0, output TEXT NOT NULL DEFAULT '',
  ts TEXT NOT NULL, PRIMARY KEY (run_id, test_id)
) WITHOUT ROWID;
CREATE INDEX idx_test_results_req ON test_results(req_id, ts);
CREATE INDEX idx_events_item ON events(item_id, seq);
`
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	raw, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(v6DDL); err != nil {
		t.Fatalf("建 v6 夹具: %v", err)
	}
	stmts := []string{
		`INSERT INTO meta(key,value) VALUES('schema_version','6'),('project_root','` + CanonicalRoot(root) + `'),('created_at','2026-12-01T00:00:00Z')`,
		`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at) VALUES('REQ-001','旧需求','用户','delivered','','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`,
		`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at) VALUES('TC-001','REQ-001','旧自动用例','auto','true','rc=0','pass','2026-12-01T00:00:01Z','abc1234','2026-12-01T00:00:00Z','2026-12-01T00:00:01Z')`,
		`INSERT INTO test_runs(id,ts,"commit",scope,scope_id,trigger,total,pass,fail,skipped,duration_ms,fingerprint) VALUES('run:old','2026-12-01T00:00:00Z','abc1234','full','','cli',1,1,0,0,12,'oldfp')`,
		`INSERT INTO test_results(run_id,test_id,req_id,status,rc,duration_ms,output,ts) VALUES('run:old','TC-001','REQ-001','pass',0,12,'ok','2026-12-01T00:00:01Z')`,
	}
	for _, q := range stmts {
		if _, err := raw.Exec(q); err != nil {
			raw.Close()
			t.Fatalf("填 v6 夹具: %v", err)
		}
	}
	raw.Close()

	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("Open 迁移 v6→v7: %v", err)
	}
	if v, _ := st.MetaValue("schema_version"); v != "7" {
		st.Close()
		t.Fatalf("迁移后 schema_version=%q 期望 7", v)
	}
	for _, c := range []struct{ table, col string }{
		{"testcases", "impact"}, {"testcases", "input_fp"},
		{"test_runs", "changed_files"}, {"test_results", "input_fp"},
	} {
		ok, cerr := columnExistsTxFromDB(t, st.db, c.table, c.col)
		if cerr != nil || !ok {
			st.Close()
			t.Fatalf("迁移后缺列 %s.%s: ok=%v err=%v", c.table, c.col, ok, cerr)
		}
	}
	// 旧数据保留
	tc, err := st.GetTest("TC-001")
	if err != nil || tc == nil || tc.Status != TestStatusPass || tc.LastCommit != "abc1234" || tc.Cmd != "true" {
		st.Close()
		t.Fatalf("旧用例数据丢失: %+v err=%v", tc, err)
	}
	if tc.Impact != "" || tc.InputFP != "" {
		st.Close()
		t.Fatalf("旧用例新列应为空: impact=%q input_fp=%q", tc.Impact, tc.InputFP)
	}
	var cf, resFP string
	if err := st.db.QueryRow(`SELECT changed_files FROM test_runs WHERE id='run:old'`).Scan(&cf); err != nil || cf != "" {
		st.Close()
		t.Fatalf("旧轮次 changed_files=%q err=%v 期望空串", cf, err)
	}
	if err := st.db.QueryRow(`SELECT input_fp FROM test_results WHERE run_id='run:old'`).Scan(&resFP); err != nil || resFP != "" {
		st.Close()
		t.Fatalf("旧结果 input_fp=%q err=%v 期望空串", resFP, err)
	}
	st.Close()

	// 二次 Open 幂等
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("二次 Open: %v", err)
	}
	if v, _ := st2.MetaValue("schema_version"); v != "7" {
		t.Fatalf("二次 Open 版本=%q 期望 7", v)
	}
	if tc2, _ := st2.GetTest("TC-001"); tc2 == nil || tc2.Status != TestStatusPass {
		t.Fatalf("二次 Open 后旧用例丢失: %+v", tc2)
	}
	st2.Close()

	// 新库直建带列
	newData, newRoot := t.TempDir(), t.TempDir()
	stNew, err := Open(newData, newRoot)
	if err != nil {
		t.Fatalf("Open 新库: %v", err)
	}
	defer stNew.Close()
	if v, _ := stNew.MetaValue("schema_version"); v != "7" {
		t.Fatalf("新库 schema_version=%q 期望 7", v)
	}
	for _, c := range []struct{ table, col string }{
		{"testcases", "impact"}, {"testcases", "input_fp"},
		{"test_runs", "changed_files"}, {"test_results", "input_fp"},
	} {
		ok, cerr := columnExistsTxFromDB(t, stNew.db, c.table, c.col)
		if cerr != nil || !ok {
			t.Fatalf("新库缺列 %s.%s: ok=%v err=%v", c.table, c.col, ok, cerr)
		}
	}
	// 新库二次 Open 幂等
	if err := stNew.Close(); err != nil {
		t.Fatal(err)
	}
	stNew2, err := Open(newData, newRoot)
	if err != nil {
		t.Fatalf("新库二次 Open: %v", err)
	}
	if v, _ := stNew2.MetaValue("schema_version"); v != "7" {
		t.Fatalf("新库二次 Open 版本=%q", v)
	}
	stNew2.Close()
}

// columnExistsTxFromDB 非事务态查列存在性（迁移测试断言用）。
func columnExistsTxFromDB(t *testing.T, db *sql.DB, table, col string) (bool, error) {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, col) {
			return true, nil
		}
	}
	return false, rows.Err()
}
