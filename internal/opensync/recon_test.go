package opensync

// recon_test.go：zb opensync recon 的退出码与输出契约测试（真实 git 临时仓，
// 零远端：recon 只读，不建裸库不推送）。

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// reconFixture 对账端到端夹具：内部仓（配置写在 internal/ops/ 下，其 git 顶层
// 即内部仓）已含一条 base 提交（common.txt）；开源仓 repo/ 与词表仅满足
// LoadConfig 校验，recon 本身不碰它们。
type reconFixture struct {
	internal string
	cfg      *Config
}

func newReconFixture(t *testing.T) *reconFixture {
	t.Helper()
	syncTestEnv(t)
	root := t.TempDir()
	internal := filepath.Join(root, "internal")
	syncTestGitRepo(t, internal)
	syncTestGit(t, internal, "config", "commit.gpgsign", "false")
	syncTestWrite(t, internal, "common.txt", "base\n")
	syncTestGit(t, internal, "add", "-A")
	syncTestGit(t, internal, "commit", "-q", "-m", "init")
	open := filepath.Join(root, "repo")
	syncTestGitRepo(t, open)
	syncTestWrite(t, internal, "ops/words.txt", "zzzneutralword\n")
	cfgPath := filepath.Join(internal, "ops", "opensync.json")
	syncTestWrite(t, internal, "ops/opensync.json",
		`{"open_repo":"../../repo","words_files":["words.txt"]}`)
	cfg, err := LoadConfig(context.Background(), cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return &reconFixture{internal: internal, cfg: cfg}
}

// commitFile 只暂存 rel 这一条路径后提交内部仓（避免把 ops 配置带进提交范围）。
func (fx *reconFixture) commitFile(t *testing.T, rel, content, msg string) {
	t.Helper()
	syncTestWrite(t, fx.internal, rel, content)
	syncTestGit(t, fx.internal, "add", "--", rel)
	syncTestGit(t, fx.internal, "commit", "-q", "-m", msg)
}

func reconTestHead(t *testing.T, dir string) string {
	t.Helper()
	return syncTestHead(t, dir)
}

func TestReconExitCodes(t *testing.T) {
	ctx := context.Background()

	t.Run("有基线有未同步 exit 2", func(t *testing.T) {
		fx := newReconFixture(t)
		base := reconTestHead(t, fx.internal)
		fx.commitFile(t, "docs/new.txt", "hello\n", "add stale commit")
		rep, code := Recon(ctx, fx.cfg, ReconOptions{From: base}, ReconHooks{})
		if code != ReconCodeStale || rep.Error != "" {
			t.Fatalf("有未同步应 exit %d：code=%d rep=%+v", ReconCodeStale, code, rep)
		}
		if len(rep.StaleCommits) != 1 || rep.StaleCommits[0].Subject != "add stale commit" {
			t.Fatalf("未同步提交清单不符：%+v", rep.StaleCommits)
		}
		if rep.StaleCommits[0].Hash == "" || rep.StaleCommits[0].Date == "" {
			t.Fatalf("未同步提交缺 hash/date：%+v", rep.StaleCommits[0])
		}
		if rep.DiffFiles != 1 {
			t.Fatalf("差异文件数应为 1，得 %d", rep.DiffFiles)
		}
		if rep.From != base || rep.Head == base {
			t.Fatalf("from/head 不符：from=%s base=%s head=%s", rep.From, base, rep.Head)
		}
	})

	t.Run("无未同步 exit 0", func(t *testing.T) {
		fx := newReconFixture(t)
		head := reconTestHead(t, fx.internal)
		rep, code := Recon(ctx, fx.cfg, ReconOptions{From: head}, ReconHooks{})
		if code != ReconCodeSynced || rep.Error != "" {
			t.Fatalf("基线=HEAD 应 exit %d：code=%d rep=%+v", ReconCodeSynced, code, rep)
		}
		if len(rep.StaleCommits) != 0 || rep.DiffFiles != 0 {
			t.Fatalf("已同步报告应零未同步零差异：%+v", rep)
		}
	})

	t.Run("缺基线 exit 3", func(t *testing.T) {
		fx := newReconFixture(t)
		rep, code := Recon(ctx, fx.cfg, ReconOptions{}, ReconHooks{})
		if code != ReconCodeNoBaseline {
			t.Fatalf("缺基线应 exit %d，得 %d（rep=%+v）", ReconCodeNoBaseline, code, rep)
		}
		if !strings.Contains(rep.Error, "缺少对账基线") {
			t.Fatalf("缺基线文案应说明缺基线：%q", rep.Error)
		}
	})

	t.Run("state 基线生效", func(t *testing.T) {
		fx := newReconFixture(t)
		base := reconTestHead(t, fx.internal)
		fx.commitFile(t, "docs/new2.txt", "x\n", "stale via state baseline")
		if err := writeLastSyncFrom(fx.cfg, base); err != nil {
			t.Fatalf("写 state: %v", err)
		}
		rep, code := Recon(ctx, fx.cfg, ReconOptions{}, ReconHooks{})
		if code != ReconCodeStale {
			t.Fatalf("state 基线对账应 exit %d，得 %d（rep=%+v）", ReconCodeStale, code, rep)
		}
		if rep.From != base || len(rep.StaleCommits) != 1 {
			t.Fatalf("state 基线未生效：from=%s want=%s stale=%+v", rep.From, base, rep.StaleCommits)
		}
	})

	t.Run("基线无效 exit 1", func(t *testing.T) {
		fx := newReconFixture(t)
		rep, code := Recon(ctx, fx.cfg, ReconOptions{From: "deadbeef"}, ReconHooks{})
		if code != ReconCodeRuntime {
			t.Fatalf("基线解析失败应 exit %d，得 %d（rep=%+v）", ReconCodeRuntime, code, rep)
		}
		if !strings.Contains(rep.Error, "不存在或无效") {
			t.Fatalf("错误文案应说明基线无效：%q", rep.Error)
		}
	})

	t.Run("配置为空 exit 1", func(t *testing.T) {
		rep, code := Recon(ctx, nil, ReconOptions{}, ReconHooks{})
		if code != ReconCodeRuntime || rep.Error == "" {
			t.Fatalf("配置为空应 exit %d 带错误：code=%d rep=%+v", ReconCodeRuntime, code, rep)
		}
	})
}

func TestReconJSONAlwaysHasStaleCommitsKey(t *testing.T) {
	ctx := context.Background()
	// 已同步形态：stale_commits 恒为数组键（可为空）且 diff_files 存在。
	fx := newReconFixture(t)
	head := reconTestHead(t, fx.internal)
	rep, code := Recon(ctx, fx.cfg, ReconOptions{From: head}, ReconHooks{})
	if code != ReconCodeSynced {
		t.Fatalf("已同步应 exit 0，得 %d", code)
	}
	var m map[string]any
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("序列化对账报告: %v", err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("对账报告非合法 JSON: %v（%s）", err, data)
	}
	arr, ok := m["stale_commits"].([]any)
	if !ok {
		t.Fatalf("已同步报告 stale_commits 缺失或非数组：%s", data)
	}
	if len(arr) != 0 {
		t.Fatalf("已同步报告 stale_commits 应为空数组：%s", data)
	}
	if _, ok := m["diff_files"]; !ok {
		t.Fatalf("已同步报告缺 diff_files 键：%s", data)
	}

	// 有未同步形态：stale_commits 数组非空、元素含 hash/date/subject 键。
	fx.commitFile(t, "docs/new3.txt", "y\n", "stale for json keys")
	rep2, code2 := Recon(ctx, fx.cfg, ReconOptions{From: head}, ReconHooks{})
	if code2 != ReconCodeStale {
		t.Fatalf("有未同步应 exit %d，得 %d", ReconCodeStale, code2)
	}
	data2, err := json.Marshal(rep2)
	if err != nil {
		t.Fatalf("序列化对账报告: %v", err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(data2, &m2); err != nil {
		t.Fatalf("对账报告非合法 JSON: %v（%s）", err, data2)
	}
	arr2, ok := m2["stale_commits"].([]any)
	if !ok || len(arr2) != 1 {
		t.Fatalf("有未同步报告 stale_commits 应恰 1 条：%s", data2)
	}
	item, ok := arr2[0].(map[string]any)
	if !ok {
		t.Fatalf("stale_commits 元素非对象：%s", data2)
	}
	for _, key := range []string{"hash", "date", "subject"} {
		if _, ok := item[key]; !ok {
			t.Fatalf("stale_commits 元素缺 %s 键：%s", key, data2)
		}
	}
}
