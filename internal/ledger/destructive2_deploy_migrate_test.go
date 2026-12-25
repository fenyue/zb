package ledger

// REQ-019 敏感面破坏性测试第二轮（2026-12-25）：部署效果判定补测（无 vcs 信息
// 构建 / worktree 取提交信息）、词级命令判定补测、真实旧库拷贝（v3/v5）自动
// 升级与幂等、只读库、并发读迁移、schema_version=99 拒开。
// 真实旧库只读拷贝到临时数据根后使用；绝不写 E:\.zcode_data。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// d2SetEnvKV 在 env 列表里替换/追加键值（Windows 键大小写不敏感）。
func d2SetEnvKV(env []string, kv ...string) []string {
	out := append([]string(nil), env...)
	for i := 0; i+1 < len(kv); i += 2 {
		key, val := kv[i], kv[i+1]
		replaced := false
		for j, e := range out {
			if len(e) > len(key) && e[len(key)] == '=' && strings.EqualFold(e[:len(key)], key) {
				out[j] = key + "=" + val
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, key+"="+val)
		}
	}
	return out
}

// TestDestructive2DeployedBuildRevisionNoVCS 强制无 vcs 信息构建（-buildvcs=false）
// 时 DeployedBuildRevision 返回 ok=false + 零值，不 panic；当前测试进程自身调用
// 也不 panic 且形态合法。
func TestDestructive2DeployedBuildRevisionNoVCS(t *testing.T) {
	if os.Getenv("ZB_D2_VCS_PROBE") == "1" {
		rev, modified, ok := DeployedBuildRevision()
		b, _ := json.Marshal(map[string]any{"rev": rev, "modified": modified, "ok": ok})
		fmt.Printf("ZB_D2_VCS_PROBE_RESULT=%s\n", b)
		return
	}
	// 当前进程直接调用：不 panic，形态合法（ok=false 必须零值，ok=true 必须 40 hex）
	rev, modified, ok := DeployedBuildRevision()
	if ok {
		if !sha40Re.MatchString(rev) {
			t.Errorf("ok=true 但 rev 非 40 位十六进制: %q", rev)
		}
	} else if rev != "" || modified {
		t.Errorf("ok=false 应返回零值，实得 rev=%q modified=%v", rev, modified)
	}

	_, file, _, callerOK := runtime.Caller(0)
	if !callerOK {
		t.Fatal("runtime.Caller(0) 失败")
	}
	pkgDir := filepath.Dir(file)
	dir := t.TempDir()
	bin := filepath.Join(dir, "vcsprobe")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "test", "-c", "-buildvcs=false", "-o", bin, ".")
	build.Dir = pkgDir
	build.Env = d2SetEnvKV(os.Environ(), "GOWORK", "off", "GIT_CONFIG_NOSYSTEM", "1")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go test -c -buildvcs=false 失败: %v\n%s", err, out)
	}
	run := exec.Command(bin, "-test.run", "^TestDestructive2DeployedBuildRevisionNoVCS$", "-test.v")
	run.Dir = dir
	run.Env = d2SetEnvKV(os.Environ(), "ZB_D2_VCS_PROBE", "1", "GOWORK", "off")
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("无 vcs 探针进程运行失败: %v\n%s", err, out)
	}
	const marker = "ZB_D2_VCS_PROBE_RESULT="
	line := ""
	for _, ln := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(ln, marker) {
			line = strings.TrimSpace(strings.TrimPrefix(ln, marker))
		}
	}
	if line == "" {
		t.Fatalf("无 vcs 探针未输出结果标记:\n%s", out)
	}
	var got struct {
		Rev      string `json:"rev"`
		Modified bool   `json:"modified"`
		OK       bool   `json:"ok"`
	}
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("探针结果 JSON 非法: %v (%q)", err, line)
	}
	if got.OK || got.Rev != "" || got.Modified {
		t.Errorf("[FINDING-P1] -buildvcs=false 构建的 exe 仍被 DeployedBuildRevision 识别为有构建提交: %+v（期望 ok=false/rev=\"\"/modified=false；否则效果判定会基于错误 rev 误记/崩溃）", got)
	}
}

// TestDestructive2IsDeployCommandWordLevelExtra 词级命令判定补充正反例
// （承接既有 TestIsDeployCommandWordLevel，不重复其条目）。
func TestDestructive2IsDeployCommandWordLevelExtra(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		// 不应记
		{`cat scripts/deploy-e.cmd`, false},
		{`grep -n deploy scripts/*.sh`, false},
		{`git log --grep deploy`, false},
		{`git -C /x log --grep deploy`, false},
		{`zb ledger note REQ-001 "deploy-e.cmd 已跑"`, false},
		{`echo deploy`, false},
		{`python -c "print('deploy')"`, false},
		{`ls deploy`, false},
		{`cd deploy && make`, false},
		{`cmd /c echo deploy`, false},
		{`bash -c "echo deploy"`, false},
		{`go test ./...`, false},
		{`git commit -m "docs: deploy-e.cmd"`, false},
		{`sed -n '1,20p' scripts/deploy-e.cmd`, false},
		{`head -5 scripts/deploy-e.cmd`, false},
		// 该记
		{`cmd /c scripts\deploy-e.cmd`, true},
		{`scripts/deploy-e.cmd`, true},
		{`bash scripts/deploy.sh`, true},
		{`python scripts/zb-release.py`, true},
		{`make deploy`, true},
		{`CMD /C Scripts\Deploy-E.CMD`, true},
		{`cmd /c "scripts\deploy-e.cmd"`, true},
		{`deploy`, true},
	}
	for _, c := range cases {
		if got := IsDeployCommand(c.cmd); got != c.want {
			if c.want {
				t.Errorf("[FINDING-P1] IsDeployCommand(%q)=false 期望 true（该记 deploy 被漏判）", c.cmd)
			} else {
				t.Errorf("[FINDING-P1] IsDeployCommand(%q)=true 期望 false（只读/参数提及 deploy 被误判）", c.cmd)
			}
		}
	}
}

// TestDestructive2GitCommitInfoWorktree 仓库是 git worktree（.git 为文件）时
// GitCommitInfo 也能取到提交三元组（含带空格路径）。
func TestDestructive2GitCommitInfoWorktree(t *testing.T) {
	skipIfNoGit(t)
	base := t.TempDir()
	isolateGitEnv(t, base)
	repo := filepath.Join(base, "main")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, repo)
	baseSHA := gitCommitFile(t, repo, "a.txt", "feat: REQ-019 base", "2026-12-25T03:00:00Z")
	wt := filepath.Join(base, "wt dir")
	runGitTest(t, repo, nil, "worktree", "add", "-q", "-b", "wt-branch", wt, "HEAD")
	fi, err := os.Stat(filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatalf("worktree .git 不存在: %v", err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("worktree .git 应为普通文件（gitdir 指针），实得 mode=%v", fi.Mode())
	}
	if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, wt, nil, "add", "-A")
	env := []string{"GIT_AUTHOR_DATE=2026-12-25T04:00:00Z", "GIT_COMMITTER_DATE=2026-12-25T04:00:00Z"}
	runGitTest(t, wt, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", "feat: REQ-019 worktree")
	wtSHA := runGitTest(t, wt, nil, "rev-parse", "HEAD")

	gotSHA, gotCT, gotSubj, err := GitCommitInfo(wt, wtSHA, 5*time.Second)
	if err != nil {
		t.Fatalf("[FINDING-P1] worktree（.git 是文件）GitCommitInfo(%s) 失败: %v", wtSHA, err)
	}
	wantCT := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC).Unix()
	if gotSHA != wtSHA || gotCT != wantCT || gotSubj != "feat: REQ-019 worktree" {
		t.Errorf("worktree GitCommitInfo 三元组不符: sha=%q ct=%d subj=%q", gotSHA, gotCT, gotSubj)
	}
	// worktree 里也能解析继承来的基础提交
	if gotSHA2, _, subj2, err := GitCommitInfo(wt, baseSHA, 5*time.Second); err != nil || gotSHA2 != baseSHA || subj2 != "feat: REQ-019 base" {
		t.Errorf("worktree GitCommitInfo(基础提交 %s): sha=%q subj=%q err=%v", baseSHA, gotSHA2, subj2, err)
	}
}

const d2RealLedgerDir = `E:\.zcode_data\db\ledger`

// d2RealLedgerFile 定位真实台账库；不存在则 skip（其他环境不跑真实库用例）。
func d2RealLedgerFile(t *testing.T, name string) string {
	t.Helper()
	dir := os.Getenv("ZB_REAL_LEDGER_DIR")
	if dir == "" {
		dir = d2RealLedgerDir
	}
	p := filepath.Join(dir, name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		t.Skipf("真实旧库 %s 不存在或不可读（仅本机验证真实升级；可设 ZB_REAL_LEDGER_DIR）", p)
	}
	return p
}

// d2CopyRealLedger 把真实旧库只读拷贝到临时数据根，meta.project_root 改为临时
// 根（库名随之改为新根 ProjectID），返回 dataDir/root/dbPath。readOnly 时给
// 临时拷贝加只读属性（cleanup 还原）。
func d2CopyRealLedger(t *testing.T, srcName string, readOnly bool) (dataDir, root, dbPath string) {
	t.Helper()
	src := d2RealLedgerFile(t, srcName)
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读真实旧库副本 %s: %v", src, err)
	}
	dataDir = t.TempDir()
	root = t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath = DBPath(dataDir, root)
	if err := os.WriteFile(dbPath, raw, 0o644); err != nil {
		t.Fatalf("写真实旧库临时拷贝: %v", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("打开临时拷贝改 project_root: %v", err)
	}
	if _, err := db.Exec(`UPDATE meta SET value=? WHERE key='project_root'`, CanonicalRoot(root)); err != nil {
		db.Close()
		t.Fatalf("改 meta.project_root: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭临时拷贝: %v", err)
	}
	if readOnly {
		if err := os.Chmod(dbPath, 0o444); err != nil {
			t.Fatalf("设只读属性: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dbPath, 0o666) })
	}
	return dataDir, root, dbPath
}

// d2MetaValue 用只读连接读 meta 单键（只读文件也能读）。
func d2MetaValue(t *testing.T, dbPath, key string) string {
	t.Helper()
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly(%s): %v", dbPath, err)
	}
	defer db.Close()
	var v string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v); err != nil {
		t.Fatalf("读 meta.%s: %v", key, err)
	}
	return v
}

// d2TableCounts 统计库内全部用户表行数（迁移前后逐表对账）。
func d2TableCounts(t *testing.T, dbPath string) map[string]int64 {
	t.Helper()
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly(%s): %v", dbPath, err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatalf("列表: %v", err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	out := make(map[string]int64, len(names))
	for _, n := range names {
		var c int64
		q := `SELECT COUNT(*) FROM "` + strings.ReplaceAll(n, `"`, `""`) + `"`
		if err := db.QueryRow(q).Scan(&c); err != nil {
			t.Fatalf("统计表 %s: %v", n, err)
		}
		out[n] = c
	}
	return out
}

func d2FileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件 %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func d2DirNames(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s: %v", dir, err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return strings.Join(names, "|")
}

func d2CheckTables(t *testing.T, st *Store, names ...string) {
	t.Helper()
	for _, name := range names {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name=?`, name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("迁移后缺 %s: n=%d err=%v", name, n, err)
		}
	}
}

// d2AssertMigratedRealCopy 真实旧库拷贝升级公共断言：版本=6、旧表行数逐表一致、
// 新表新索引存在、二次打开幂等且不再有写事务（库文件字节与目录条目不变）。
func d2AssertMigratedRealCopy(t *testing.T, dataDir, root, dbPath, wantVersion string) {
	t.Helper()
	if got := d2MetaValue(t, dbPath, "schema_version"); got != wantVersion {
		t.Fatalf("真实拷贝初始版本=%q 期望 %q（夹具形态不符）", got, wantVersion)
	}
	before := d2TableCounts(t, dbPath)
	if len(before) == 0 {
		t.Fatal("夹具表清单为空")
	}
	if _, ok := before["events"]; !ok {
		t.Fatalf("夹具缺 events 表: %v", before)
	}
	st, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("OpenExisting(%s 拷贝): %v", wantVersion, err)
	}
	if st.MigrateErr() != nil {
		st.Close()
		t.Fatalf("OpenExisting 迁移 %s→6 失败: %v", wantVersion, st.MigrateErr())
	}
	if v, _ := st.MetaValue("schema_version"); v != "6" {
		st.Close()
		t.Fatalf("迁移后 schema_version=%q 期望 6", v)
	}
	d2CheckTables(t, st, "test_runs", "test_results", "idx_test_results_req", "idx_events_item")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	after := d2TableCounts(t, dbPath)
	for tbl, n := range before {
		if after[tbl] != n {
			t.Errorf("[FINDING-P1] 真实 %s 拷贝迁移改动了旧表 %s 行数: %d → %d", wantVersion, tbl, n, after[tbl])
		}
	}
	for _, nt := range []string{"test_runs", "test_results"} {
		if _, ok := after[nt]; !ok {
			t.Errorf("迁移后缺新表 %s", nt)
		}
	}

	// 二次打开幂等且不再有写事务（只读属性覆盖写路径 + 字节/目录条目比对）
	hashBefore := d2FileSHA(t, dbPath)
	entriesBefore := d2DirNames(t, Dir(dataDir))
	st2, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("二次 OpenExisting: %v", err)
	}
	if st2.MigrateErr() != nil {
		st2.Close()
		t.Fatalf("二次打开 MigrateErr=%v 期望 nil", st2.MigrateErr())
	}
	if v, _ := st2.MetaValue("schema_version"); v != "6" {
		st2.Close()
		t.Fatalf("二次打开版本=%q", v)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	if got := d2FileSHA(t, dbPath); got != hashBefore {
		t.Errorf("[FINDING-P1] 二次 OpenExisting 改写了库文件（有写事务）: %s → %s", hashBefore, got)
	}
	if got := d2DirNames(t, Dir(dataDir)); got != entriesBefore {
		t.Errorf("[FINDING-P2] 二次 OpenExisting 改动了台账目录条目: %q → %q", entriesBefore, got)
	}
}

// TestDestructive2RealV3CopyMigrate 真实 v3 库（ce8321e971a4.db）拷贝自动升级。
func TestDestructive2RealV3CopyMigrate(t *testing.T) {
	dataDir, root, dbPath := d2CopyRealLedger(t, "ce8321e971a4.db", false)
	d2AssertMigratedRealCopy(t, dataDir, root, dbPath, "3")
}

// TestDestructive2RealV5CopyMigrate 真实 v5 库（63a0a0ac7c9d.db）拷贝自动升级。
func TestDestructive2RealV5CopyMigrate(t *testing.T) {
	dataDir, root, dbPath := d2CopyRealLedger(t, "63a0a0ac7c9d.db", false)
	before := d2TableCounts(t, dbPath)
	d2AssertMigratedRealCopy(t, dataDir, root, dbPath, "5")
	after := d2TableCounts(t, dbPath)
	if before["events"] == 0 && after["events"] != 0 {
		t.Errorf("真实 v5 拷贝 events 行数异常: %d → %d", before["events"], after["events"])
	}
}

// TestDestructive2RealReadOnlyMigrate 只读文件（Windows 只读属性）：打开可读、
// MigrateErr() 非空、版本与旧数据不被破坏。
func TestDestructive2RealReadOnlyMigrate(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("只读属性语义用例仅在 Windows 验证")
	}
	dataDir, root, dbPath := d2CopyRealLedger(t, "63a0a0ac7c9d.db", true)
	beforeCounts := d2TableCounts(t, dbPath)
	st, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("[FINDING-P1] 只读旧库 OpenExisting 应返回可读句柄（迁移错误记 MigrateErr），实得错误: %v", err)
	}
	defer st.Close()
	if st.MigrateErr() == nil {
		t.Errorf("[FINDING-P1] 只读旧库 OpenExisting MigrateErr()=nil，期望非空（迁移必须失败且不得静默）")
	} else if !strings.Contains(st.MigrateErr().Error(), "readonly") && !strings.Contains(st.MigrateErr().Error(), "只读") {
		t.Logf("只读库 MigrateErr 文案: %v", st.MigrateErr())
	}
	if v, _ := st.MetaValue("schema_version"); v != "5" {
		t.Errorf("只读旧库版本被改写: %q 期望 5", v)
	}
	// 旧数据仍可读（真实 v5 有 2 条 events / 1 条 trace_intakes）
	evs, err := st.Events(0, "")
	if err != nil || len(evs) != 2 {
		t.Errorf("只读旧库事件可读性异常: len=%d err=%v（期望 2）", len(evs), err)
	}
	st.Close()
	afterCounts := d2TableCounts(t, dbPath)
	for tbl, n := range beforeCounts {
		if afterCounts[tbl] != n {
			t.Errorf("只读打开改动了表 %s 行数: %d → %d", tbl, n, afterCounts[tbl])
		}
	}
}

// TestDestructive2Schema99RejectReal 真实 v5 拷贝把 schema_version 改成 99：
// Open 拒开返回错；OpenExisting 返回可读句柄 + MigrateErr 非空；不崩溃、不改写版本。
func TestDestructive2Schema99RejectReal(t *testing.T) {
	dataDir, root, dbPath := d2CopyRealLedger(t, "63a0a0ac7c9d.db", false)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE meta SET value='99' WHERE key='schema_version'`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dataDir, root); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Errorf("[FINDING-P1] schema_version=99 时 Open 应拒开并报 schema_version，实得 err=%v", err)
	}
	st, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("[FINDING-P1] schema_version=99 时 OpenExisting 不应崩溃/报错（应记 MigrateErr）: %v", err)
	}
	defer st.Close()
	if st.MigrateErr() == nil || !strings.Contains(st.MigrateErr().Error(), "schema_version") {
		t.Errorf("[FINDING-P1] schema_version=99 MigrateErr=%v 期望含 schema_version", st.MigrateErr())
	}
	if v, _ := st.MetaValue("schema_version"); v != "99" {
		t.Errorf("拒迁后版本被改写: %q", v)
	}
	evs, err := st.Events(0, "")
	if err != nil || len(evs) != 2 {
		t.Errorf("拒迁后旧数据不可读: len=%d err=%v", len(evs), err)
	}
}

// TestDestructive2MigrateConcurrentReaders 迁移进行中另一 goroutine 循环
// OpenReadOnly 读：允许 database is locked 类瞬错，但不得 panic/损坏库，结束后
// 各库版本=6 且可读。
func TestDestructive2MigrateConcurrentReaders(t *testing.T) {
	const copies = 12
	type cp struct{ dataDir, root, dbPath string }
	list := make([]cp, 0, copies)
	for i := 0; i < copies; i++ {
		d, r, p := d2CopyRealLedger(t, "63a0a0ac7c9d.db", false)
		list = append(list, cp{d, r, p})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var reads int
	var errs []string
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, c := range list {
				db, err := OpenReadOnly(c.dbPath)
				if err != nil {
					mu.Lock()
					errs = append(errs, "open: "+err.Error())
					mu.Unlock()
					continue
				}
				var ver string
				verr := db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver)
				var evCount int
				cerr := db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&evCount)
				_ = db.Close()
				mu.Lock()
				reads++
				if verr != nil && !d2AllowedLockErr(verr) {
					errs = append(errs, "meta: "+verr.Error())
				}
				if cerr != nil && !d2AllowedLockErr(cerr) {
					errs = append(errs, "events: "+cerr.Error())
				}
				mu.Unlock()
			}
			runtime.Gosched()
		}
	}()
	for _, c := range list {
		st, err := OpenExisting(c.dataDir, c.root)
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("并发读期间 OpenExisting 失败: %v", err)
		}
		if st.MigrateErr() != nil {
			st.Close()
			close(stop)
			wg.Wait()
			t.Fatalf("并发读期间迁移失败: %v", st.MigrateErr())
		}
		_ = st.Close()
	}
	close(stop)
	wg.Wait()
	for _, e := range errs {
		t.Errorf("[FINDING-P1] 迁移并发读出现非锁类错误（可能损坏/丢表）: %s", e)
	}
	mu.Lock()
	gotReads := reads
	mu.Unlock()
	if gotReads == 0 {
		t.Log("[OBS-P3] 并发读 goroutine 未完成任何一轮读（迁移过快未重叠），结束态仍已校验")
	}
	for i, c := range list {
		if v := d2MetaValue(t, c.dbPath, "schema_version"); v != "6" {
			t.Errorf("拷贝[%d] 迁移后版本=%q 期望 6", i, v)
		}
		counts := d2TableCounts(t, c.dbPath)
		if counts["events"] != 2 || counts["trace_intakes"] != 1 {
			t.Errorf("拷贝[%d] 迁移后旧数据行数异常: %v", i, counts)
		}
	}
}

func d2AllowedLockErr(err error) bool {
	if err == nil {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "busy")
}
