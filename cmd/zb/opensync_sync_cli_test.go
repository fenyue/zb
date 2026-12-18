package main

// opensync_sync_cli_test.go：zb opensync sync 的 CLI 级测试（真实入口
// cmdOpensync + 两个临时本地仓库：一个内部仓、一个开源仓，外加本地裸库当
// 开源仓 origin）。零真实环境与真实凭据，配置文件写在临时内部仓的 ops/ 下。

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type opensyncSyncFixture struct {
	root     string
	internal string
	open     string
	bare     string
	cfgPath  string
}

func syncTestInitRepo(t *testing.T, dir string) {
	t.Helper()
	opensyncTestRepo(t, dir)
	opensyncTestGit(t, dir, "config", "commit.gpgsign", "false")
}

func opensyncNewSyncFixture(t *testing.T) *opensyncSyncFixture {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ZB_OPENSYNC_CONFIG", "")
	t.Setenv("ZB_OPENSYNC_OPEN_REPO", "")
	t.Setenv("ZB_OPENSYNC_PROXY", "")
	t.Setenv("ZB_OPENSYNC_SSH_KEY", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	opensyncTestEnableCopiedShell(t)

	internal := filepath.Join(root, "internal")
	open := filepath.Join(root, "open")
	syncTestInitRepo(t, internal)
	syncTestInitRepo(t, open)
	opensyncTestGit(t, open, "symbolic-ref", "HEAD", "refs/heads/main")

	opensyncTestWrite(t, internal, "common.txt", "base\n")
	opensyncTestWrite(t, internal, "README.md", "internal readme v1\n")
	opensyncTestWrite(t, open, "common.txt", "base\n")
	opensyncTestStage(t, internal)
	opensyncTestGit(t, internal, "commit", "-q", "-m", "init")
	opensyncTestStage(t, open)
	opensyncTestGit(t, open, "commit", "-q", "-m", "init")

	bare := filepath.Join(root, "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, bare, "init", "--bare", "-q")
	opensyncTestGit(t, open, "remote", "add", "origin", bare)

	opsDir := filepath.Join(internal, "ops")
	opensyncTestWrite(t, opsDir, "words.txt", "zzzneutralword\n")
	cfgPath := filepath.Join(opsDir, "opensync.json")
	fx := &opensyncSyncFixture{
		root:     root,
		internal: internal,
		open:     open,
		bare:     bare,
		cfgPath:  cfgPath,
	}
	fx.writeConfig(t, nil)
	return fx
}

func (fx *opensyncSyncFixture) configDir() string {
	return filepath.Dir(fx.cfgPath)
}

func (fx *opensyncSyncFixture) writeConfig(t *testing.T, extra map[string]any) {
	t.Helper()
	cfg := map[string]any{
		"open_repo":   "../../open",
		"open_remote": "origin",
		"open_branch": "main",
		"words_files": []string{"words.txt"},
	}
	for k, v := range extra {
		cfg[k] = v
	}
	opensyncTestWriteJSON(t, fx.cfgPath, cfg)
}

// commitInternal 只暂存 rel 这一条路径后提交内部仓，避免把临时 ops 配置
// 带进提交范围；返回提交后的 HEAD。
func (fx *opensyncSyncFixture) commitInternal(t *testing.T, rel, content, msg string) string {
	t.Helper()
	opensyncTestWrite(t, fx.internal, rel, content)
	opensyncTestGit(t, fx.internal, "add", "--", rel)
	opensyncTestGit(t, fx.internal, "commit", "-q", "-m", msg)
	return opensyncTestHead(t, fx.internal)
}

func opensyncTestSync(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cmdOpensync(append([]string{"sync"}, args...), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

type opensyncSyncEntryJSON struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Action string `json:"action"`
	Reason string `json:"reason"`
}

type opensyncSyncReportJSON struct {
	From       string                  `json:"from"`
	To         string                  `json:"to"`
	Entries    []opensyncSyncEntryJSON `json:"entries"`
	Applied    bool                    `json:"applied"`
	RolledBack bool                    `json:"rolled_back"`
	Check      struct {
		Hits      int `json:"hits"`
		Accepted  int `json:"accepted"`
		Unchecked int `json:"unchecked"`
	} `json:"check"`
	Next  string `json:"next"`
	Error string `json:"error"`
}

func opensyncParseSyncJSON(t *testing.T, stdout string) opensyncSyncReportJSON {
	t.Helper()
	var rep opensyncSyncReportJSON
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("sync --json stdout 非法 JSON: %v（%q）", err, stdout)
	}
	if rep.Entries == nil {
		t.Fatalf("sync --json entries 应为数组而非 null（%q）", stdout)
	}
	return rep
}

func opensyncTestLastSyncFrom(t *testing.T, configDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(configDir, opensyncStateFileNameForTest))
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatalf("读取 state 失败: %v", err)
	}
	var st struct {
		LastOKStrategy string `json:"last_ok_strategy"`
		LastSyncFrom   string `json:"last_sync_from"`
		At             string `json:"at"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatalf("解析 state 失败: %v（%q）", err, data)
	}
	return st.LastSyncFrom
}

const opensyncStateFileNameForTest = "opensync.state.json"

func opensyncTestSyncEntry(t *testing.T, rep opensyncSyncReportJSON, path string) opensyncSyncEntryJSON {
	t.Helper()
	for _, e := range rep.Entries {
		if e.Path == path {
			return e
		}
	}
	t.Fatalf("报告 entries 缺 %s：%+v", path, rep.Entries)
	return opensyncSyncEntryJSON{}
}

func TestOpensyncSyncDryRunReports(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	from := opensyncTestHead(t, fx.internal)
	fx.commitInternal(t, "common.txt", "theirs\n", "feat: 变更标题")
	fx.commitInternal(t, "new.txt", "brand new\n", "add new file")
	to := fx.commitInternal(t, "README.md", "internal readme v2\n", "update readme")

	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--json")
	if code != 0 {
		t.Fatalf("dry-run 应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParseSyncJSON(t, out)
	if rep.From != from || rep.To != to {
		t.Fatalf("from/to 应为解析后的完整提交号：want %s..%s got %+v", from, to, rep)
	}
	if rep.Applied || rep.RolledBack || rep.Next != "" {
		t.Fatalf("dry-run 不应落地/回滚/给下一步命令：%+v", rep)
	}
	if len(rep.Entries) != 2 {
		t.Fatalf("导出边界（README.md 等）应被过滤，只得 common.txt 与 new.txt：%+v", rep.Entries)
	}
	common := opensyncTestSyncEntry(t, rep, "common.txt")
	if common.Status != "M" || common.Action != "apply" {
		t.Fatalf("common.txt 应为 M/apply：%+v", common)
	}
	newFile := opensyncTestSyncEntry(t, rep, "new.txt")
	if newFile.Status != "A" || newFile.Action != "apply" {
		t.Fatalf("new.txt 应为 A/apply：%+v", newFile)
	}
	for _, e := range rep.Entries {
		if e.Path == "README.md" {
			t.Fatalf("默认排除表应过滤 README.md：%+v", e)
		}
	}

	// 默认只报告不改文件：开源仓内容与状态都不动。
	data, err := os.ReadFile(filepath.Join(fx.open, "common.txt"))
	if err != nil || string(data) != "base\n" {
		t.Fatalf("dry-run 不应改动开源仓 common.txt：%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(fx.open, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不应写入开源仓 new.txt: %v", err)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != "" {
		t.Fatalf("dry-run 不应写 last_sync_from：%q", last)
	}
}

func TestOpensyncSyncApplyClean(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	from := opensyncTestHead(t, fx.internal)
	fx.commitInternal(t, "common.txt", "theirs\n", "feat: 变更标题")
	to := fx.commitInternal(t, "new.txt", "brand new\n", "feat: 第二条")

	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
	if code != 0 {
		t.Fatalf("干净改动 --apply 应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParseSyncJSON(t, out)
	if !rep.Applied || rep.RolledBack || rep.Check.Hits != 0 || rep.Check.Unchecked != 0 {
		t.Fatalf("apply 成功报告字段不符：%+v", rep)
	}
	data, err := os.ReadFile(filepath.Join(fx.open, "common.txt"))
	if err != nil || string(data) != "theirs\n" {
		t.Fatalf("开源仓 common.txt 应更新为 theirs：%q err=%v", data, err)
	}
	data, err = os.ReadFile(filepath.Join(fx.open, "new.txt"))
	if err != nil || string(data) != "brand new\n" {
		t.Fatalf("开源仓 new.txt 应写入：%q err=%v", data, err)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != to {
		t.Fatalf("state last_sync_from 应记录 to=%s，得 %q", to, last)
	}
	short := strings.TrimSpace(opensyncTestGit(t, fx.internal, "rev-parse", "--short", to))
	subject := strings.TrimSpace(opensyncTestGit(t, fx.internal, "log", "-1", "--format=%s", to))
	wantNext := `zb opensync push --commit --message "feat: 同步 ` + filepath.Base(fx.internal) + ` ` + short + `——` + subject + `"`
	if rep.Next != wantNext {
		t.Fatalf("建议的下一条命令不符：\nwant %s\ngot  %s", wantNext, rep.Next)
	}
	if !strings.Contains(out+errOut, wantNext) {
		t.Fatalf("进度输出应打印建议的下一条命令：stdout=%q stderr=%q", out, errOut)
	}
}

func TestOpensyncSyncRefusesDirty(t *testing.T) {
	t.Run("未暂存改动", func(t *testing.T) {
		fx := opensyncNewSyncFixture(t)
		from := opensyncTestHead(t, fx.internal)
		fx.commitInternal(t, "common.txt", "theirs\n", "change")
		opensyncTestWrite(t, fx.open, "common.txt", "dirty open\n")

		code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
		if code != 3 {
			t.Fatalf("开源仓未暂存改动应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if !strings.Contains(errOut, "开源仓存在未提交改动") {
			t.Fatalf("应说明开源仓不干净：stderr=%q", errOut)
		}
		rep := opensyncParseSyncJSON(t, out)
		if rep.Applied || rep.RolledBack || len(rep.Entries) != 0 {
			t.Fatalf("前置不过不应落地或报告条目：%+v", rep)
		}
		if data, _ := os.ReadFile(filepath.Join(fx.open, "common.txt")); string(data) != "dirty open\n" {
			t.Fatalf("前置不过不应改开源仓文件：%q", data)
		}
	})
	t.Run("已暂存改动", func(t *testing.T) {
		fx := opensyncNewSyncFixture(t)
		from := opensyncTestHead(t, fx.internal)
		fx.commitInternal(t, "common.txt", "theirs\n", "change")
		opensyncTestWrite(t, fx.open, "common.txt", "staged open\n")
		opensyncTestStage(t, fx.open)

		code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
		if code != 3 {
			t.Fatalf("开源仓已暂存改动应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if !strings.Contains(errOut, "开源仓存在未提交改动") {
			t.Fatalf("应说明开源仓不干净：stderr=%q", errOut)
		}
		rep := opensyncParseSyncJSON(t, out)
		if rep.Applied || len(rep.Entries) != 0 {
			t.Fatalf("前置不过不应落地：%+v", rep)
		}
	})
}

func TestOpensyncSyncRollsBackOnHit(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	from := opensyncTestHead(t, fx.internal)
	fx.commitInternal(t, "common.txt", "theirs\n", "modify")
	fx.commitInternal(t, "leak.txt", "zzzneutralword\n", "add leak")

	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
	if code != 2 {
		t.Fatalf("落地后检查有命中应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParseSyncJSON(t, out)
	if rep.Applied || !rep.RolledBack || rep.Check.Hits == 0 || rep.Check.Unchecked != 0 {
		t.Fatalf("命中回滚报告字段不符：%+v", rep)
	}
	if !strings.Contains(errOut, "回滚") {
		t.Fatalf("错误输出应说明已整体回滚：%q", errOut)
	}

	// 开源仓回到运行前：被修改的文件还原，新建文件删除并清掉索引登记。
	data, err := os.ReadFile(filepath.Join(fx.open, "common.txt"))
	if err != nil || string(data) != "base\n" {
		t.Fatalf("回滚应还原 common.txt 为 base：%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(fx.open, "leak.txt")); !os.IsNotExist(err) {
		t.Fatalf("回滚应删除新建的 leak.txt: %v", err)
	}
	if lsFiles := opensyncTestGitOut(t, fx.open, "ls-files"); strings.Contains(lsFiles, "leak.txt") {
		t.Fatalf("回滚应 git rm --cached 清掉 leak.txt 的索引登记：%q", lsFiles)
	}
	if status := opensyncTestGitOut(t, fx.open, "status", "--porcelain", "--untracked-files=no"); status != "" {
		t.Fatalf("回滚后开源仓已跟踪改动应为空：%q", status)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != "" {
		t.Fatalf("回滚后不应记录 last_sync_from：%q", last)
	}
}

func TestOpensyncSyncAllOrNothing(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	from := opensyncTestHead(t, fx.internal)
	// 开源仓自己改过 common.txt 并提交；内部仓改了同一行，同时有一个干净的新增文件。
	opensyncTestWrite(t, fx.open, "common.txt", "local change\n")
	opensyncTestStage(t, fx.open)
	opensyncTestGit(t, fx.open, "commit", "-q", "-m", "local")
	fx.commitInternal(t, "common.txt", "internal change\n", "internal change")
	fx.commitInternal(t, "clean.txt", "clean\n", "add clean")

	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
	if code != 5 {
		t.Fatalf("有冲突文件需人工处理应 exit 5，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParseSyncJSON(t, out)
	if rep.Applied || rep.RolledBack {
		t.Fatalf("有文件需人工处理时不落地也不回滚：%+v", rep)
	}
	conflict := opensyncTestSyncEntry(t, rep, "common.txt")
	if conflict.Status != "M" || conflict.Action != "manual" || conflict.Reason == "" {
		t.Fatalf("common.txt 应判 manual 且给原因：%+v", conflict)
	}
	clean := opensyncTestSyncEntry(t, rep, "clean.txt")
	if clean.Status != "A" || clean.Action != "apply" {
		t.Fatalf("clean.txt 应判 apply：%+v", clean)
	}
	// 全有或全无：一个文件都不改。
	if data, _ := os.ReadFile(filepath.Join(fx.open, "common.txt")); string(data) != "local change\n" {
		t.Fatalf("有 manual 时应一个文件都不改：common.txt=%q", data)
	}
	if _, err := os.Stat(filepath.Join(fx.open, "clean.txt")); !os.IsNotExist(err) {
		t.Fatalf("有 manual 时不应写入 clean.txt: %v", err)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != "" {
		t.Fatalf("未落地不应写 last_sync_from：%q", last)
	}
	if !strings.Contains(errOut, "common.txt") {
		t.Fatalf("错误输出应报告需人工处理的文件清单：%q", errOut)
	}
}

func TestOpensyncSyncTracksNewFiles(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	from := opensyncTestHead(t, fx.internal)
	to := fx.commitInternal(t, "added.txt", "new content\n", "add file")

	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
	if code != 0 {
		t.Fatalf("新增文件同步应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	lsFiles := opensyncTestGitOut(t, fx.open, "ls-files")
	if !strings.Contains(lsFiles, "added.txt") {
		t.Fatalf("sync --apply 应把新建文件 git add -N 登记为已跟踪：%q", lsFiles)
	}

	// 随后的 push --commit 应能提交新增文件并推送到远端；state 的 last_sync_from 保留。
	code2, out2, errOut2 := opensyncTestPush(t, "--config", fx.cfgPath,
		"--commit", "--message", "sync new file", "--json")
	if code2 != 0 {
		t.Fatalf("同步后 push --commit 应成功 exit 0，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
	show := opensyncTestGitOut(t, fx.open, "show", "--name-only", "--pretty=format:", "HEAD")
	if !strings.Contains(show, "added.txt") {
		t.Fatalf("push --commit 应提交新增文件 added.txt，HEAD 文件=%q", show)
	}
	headOpen := opensyncTestHead(t, fx.open)
	if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != headOpen+" refs/heads/main" {
		t.Fatalf("远端应指向推送后的开源仓 HEAD %s，得 %q", headOpen, refs)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != to {
		t.Fatalf("push 后 state 应保留 last_sync_from=%s，得 %q", to, last)
	}
}

func TestOpensyncSyncNeedsFrom(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--json")
	if code != 3 {
		t.Fatalf("缺少起点应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(errOut, "--from") {
		t.Fatalf("缺少起点应明确提示用 --from 指定：stderr=%q", errOut)
	}
	rep := opensyncParseSyncJSON(t, out)
	if rep.Applied || rep.RolledBack || len(rep.Entries) != 0 {
		t.Fatalf("缺少起点报告应无条目且未落地：%+v", rep)
	}
}

func TestOpensyncSyncPrecheckExits(t *testing.T) {
	t.Run("起点不存在", func(t *testing.T) {
		fx := opensyncNewSyncFixture(t)
		code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", "deadbeef", "--json")
		if code != 3 {
			t.Fatalf("起点不存在应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if !strings.Contains(errOut, "起点") {
			t.Fatalf("错误应说明起点无效：%q", errOut)
		}
	})
	t.Run("终点不存在", func(t *testing.T) {
		fx := opensyncNewSyncFixture(t)
		from := opensyncTestHead(t, fx.internal)
		code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--to", "deadbeef", "--json")
		if code != 3 {
			t.Fatalf("终点不存在应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if !strings.Contains(errOut, "终点") {
			t.Fatalf("错误应说明终点无效：%q", errOut)
		}
	})
	t.Run("起点非终点祖先", func(t *testing.T) {
		fx := opensyncNewSyncFixture(t)
		oldHead := opensyncTestHead(t, fx.internal)
		newHead := fx.commitInternal(t, "common.txt", "next\n", "next")
		code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", newHead, "--to", oldHead, "--json")
		if code != 3 {
			t.Fatalf("起点不是终点祖先应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if !strings.Contains(errOut, "祖先") {
			t.Fatalf("错误应说明祖先关系不成立：%q", errOut)
		}
	})
}

func TestOpensyncSyncNoChangesAndStateDefaultFrom(t *testing.T) {
	fx := opensyncNewSyncFixture(t)
	from := opensyncTestHead(t, fx.internal)

	// 无变更：打印「无需同步」退出 0，不写 state。
	code, out, errOut := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from)
	if code != 0 {
		t.Fatalf("无变更应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(out, "无需同步") {
		t.Fatalf("无变更应打印「无需同步」：stdout=%q stderr=%q", out, errOut)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != "" {
		t.Fatalf("dry-run 无变更不应写 state：%q", last)
	}

	// 有变更：apply 记录 last_sync_from，下一次不传 --from 应默认从它开始。
	fx.commitInternal(t, "common.txt", "theirs\n", "feat: 变更标题")
	to := opensyncTestHead(t, fx.internal)
	code2, out2, errOut2 := opensyncTestSync(t, "--config", fx.cfgPath, "--from", from, "--apply", "--json")
	if code2 != 0 {
		t.Fatalf("apply 应成功 exit 0，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
	if last := opensyncTestLastSyncFrom(t, fx.configDir()); last != to {
		t.Fatalf("apply 应记录 last_sync_from=%s，得 %q", to, last)
	}
	// 提交开源仓落地结果，内部仓再来一个提交，然后省略 --from。
	opensyncTestStage(t, fx.open)
	opensyncTestGit(t, fx.open, "commit", "-q", "-m", "sync")
	nextTo := fx.commitInternal(t, "common.txt", "next theirs\n", "feat: 下一变更")
	code3, out3, errOut3 := opensyncTestSync(t, "--config", fx.cfgPath, "--apply", "--json")
	if code3 != 0 {
		t.Fatalf("省略 --from 时应从 state.last_sync_from 起并成功 exit 0，得 %d（stdout=%q stderr=%q）", code3, out3, errOut3)
	}
	rep := opensyncParseSyncJSON(t, out3)
	if rep.From != to || rep.To != nextTo || !rep.Applied {
		t.Fatalf("省略 --from 的起点应为 state.last_sync_from=%s、终点=%s：%+v", to, nextTo, rep)
	}
	if data, _ := os.ReadFile(filepath.Join(fx.open, "common.txt")); string(data) != "next theirs\n" {
		t.Fatalf("第二次同步应更新开源仓 common.txt：%q", data)
	}
}
