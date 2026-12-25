package ledger

// 部署识别与效果判定测试（2026-12-25 REQ-019 修正）：词级 IsDeployCommand /
// DeployedBuildRevision / HasHookEvent / GitCommitInfo。假根零真实环境。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsDeployCommandWordLevel(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		// 命中：被执行的命令是部署脚本 / deploy 本身 / 子命令 deploy
		{`cmd /c scripts\deploy-e.cmd`, true},
		{`cmd //c "F:\\code\\AI\\AITool\\scripts\\deploy-e.cmd"`, true},
		{`./scripts/deploy.sh`, true},
		{`python -X utf8 scripts/zb-release.py`, true},
		{`npm run deploy`, true},
		{`make deploy`, true},
		{`ZB_X=1 cmd /c scripts\deploy-e.cmd`, true},
		{`bash scripts/deploy-e.cmd`, true},
		{`sudo env A=B bash scripts/deploy.sh`, true},
		{`cd /a && make deploy`, true},
		{`deploy`, true},
		{`scripts\deploy.ps1`, true},
		{`yarn run deploy`, true},
		// 不命中：只读查看 / 参数里提到 deploy / 空串
		{`zb ledger update REQ-014 --project "F:/x" --deliverable "task verify / test.sh / deploy-e 自动门"`, false},
		{`grep -n "trace run" scripts/deploy-e.cmd`, false},
		{`cat scripts/deploy-e.cmd`, false},
		{`echo deploy`, false},
		{`ls deploy/`, false},
		{`git log --oneline`, false},
		{`sed -n 1,20p scripts/deploy-e.cmd`, false},
		{`head -5 deploy.sh`, false},
		{`zb ledger show deploy`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := IsDeployCommand(c.cmd); got != c.want {
			t.Errorf("IsDeployCommand(%q)=%v 期望 %v", c.cmd, got, c.want)
		}
	}
}

func TestDeployedBuildRevision(t *testing.T) {
	rev, modified, ok := DeployedBuildRevision()
	if !ok {
		// 未嵌入 VCS 信息（如 -buildvcs=false）：不 panic 且返回零值即可
		if rev != "" || modified {
			t.Fatalf("ok=false 时应返回零值，实得 rev=%q modified=%v", rev, modified)
		}
		return
	}
	if !sha40Re.MatchString(rev) {
		t.Fatalf("ok=true 时 rev 应为 40 位十六进制，实得 %q", rev)
	}
	t.Logf("go test 二进制构建提交 rev=%s modified=%v", rev, modified)
}

func TestHasHookEvent(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	key := "deploy:" + strings.Repeat("a", 40)

	// 无库：false,nil 且不新建库文件/目录
	exists, err := HasHookEvent(dataDir, root, key)
	if err != nil || exists {
		t.Fatalf("无库应 (false,nil)，实得 (%v,%v)", exists, err)
	}
	if _, statErr := os.Stat(Dir(dataDir)); !os.IsNotExist(statErr) {
		t.Fatalf("HasHookEvent 不应建库目录，stat err=%v", statErr)
	}

	// 记一条 deploy 事件后：该 key 存在，其他 key 不存在
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordDeploy(strings.Repeat("a", 40), "sess"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	exists, err = HasHookEvent(dataDir, root, key)
	if err != nil || !exists {
		t.Fatalf("已记录 key 应 (true,nil)，实得 (%v,%v)", exists, err)
	}
	exists, err = HasHookEvent(dataDir, root, "deploy:"+strings.Repeat("b", 40))
	if err != nil || exists {
		t.Fatalf("未记录 key 应 (false,nil)，实得 (%v,%v)", exists, err)
	}
}

func TestGitCommitInfo(t *testing.T) {
	skipIfNoGit(t)
	root := t.TempDir()
	initGitRepo(t, root)
	const subject = "fix: REQ-019 部署识别"
	sha := gitCommitFile(t, root, "a.txt", subject, "2026-12-25T03:00:00Z")

	gotSHA, ct, subj, err := GitCommitInfo(root, sha, 5*time.Second)
	if err != nil {
		t.Fatalf("GitCommitInfo: %v", err)
	}
	if gotSHA != sha || subj != subject {
		t.Fatalf("sha/subject 不符: got=%q subj=%q want=%q %q", gotSHA, subj, sha, subject)
	}
	wantCT := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC).Unix()
	if ct != wantCT {
		t.Fatalf("commitUnix=%d 期望 %d", ct, wantCT)
	}

	// 非 40 位十六进制（含选项注入形态）→ 错误
	for _, bad := range []string{"abc1234", "--help", strings.Repeat("z", 40)} {
		if _, _, _, err := GitCommitInfo(root, bad, 5*time.Second); err == nil {
			t.Errorf("非法 rev %q 应报错", bad)
		}
	}
	// 不存在的 40 位提交 → 错误
	if _, _, _, err := GitCommitInfo(root, strings.Repeat("d", 40), 5*time.Second); err == nil {
		t.Error("不存在的提交应报错")
	}
}

// TestRecordDeployEventWithTimeoutPayload deploy 事件 via/modified 字段：
// exe 带 modified（false 也显式写出），cmd 只带 via，老入口 payload 不变。
func TestRecordDeployEventWithTimeoutPayload(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	if err := RecordDeployEventWithTimeout(dataDir, root, sha1, "s1", "exe", true, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := RecordDeployEventWithTimeout(dataDir, root, sha2, "s1", "exe", false, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := RecordDeployEventWithTimeout(dataDir, root, sha3, "s1", "cmd", false, time.Second); err != nil {
		t.Fatal(err)
	}
	evs, err := ReadEvents(DBPath(dataDir, root), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	byRef := map[string]Event{}
	for _, e := range evs {
		if e.Kind == "deploy" {
			byRef[e.Ref] = e
		}
	}
	check := func(sha, wantVia string, wantModified *bool) {
		t.Helper()
		e, ok := byRef[sha]
		if !ok {
			t.Fatalf("缺 deploy 事件 %s", sha)
		}
		var p struct {
			SHA      string `json:"sha"`
			Via      string `json:"via"`
			Modified *bool  `json:"modified"`
		}
		if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
			t.Fatalf("payload 非法: %v (%q)", err, e.Payload)
		}
		if p.SHA != sha || p.Via != wantVia {
			t.Fatalf("payload 不符: %+v", p)
		}
		if wantModified == nil {
			if p.Modified != nil {
				t.Fatalf("via=cmd 不应带 modified: %q", e.Payload)
			}
		} else if p.Modified == nil || *p.Modified != *wantModified {
			t.Fatalf("modified=%v 期望 %v: %q", p.Modified, *wantModified, e.Payload)
		}
	}
	tr, fa := true, false
	check(sha1, "exe", &tr)
	check(sha2, "exe", &fa)
	check(sha3, "cmd", nil)
	if _, err := os.Stat(filepath.Join(Dir(dataDir), ProjectID(root)+".db")); err != nil {
		t.Fatalf("台账库应存在: %v", err)
	}
}
