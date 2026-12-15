package dualdispatch

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
)

func writeAgentFile(t *testing.T, dir, filename, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// allPairs 是既有用例显式「三源全开」配置；Pairs=nil 的旧「未配置=全开」
// 行为另有独立用例覆盖（TestPairGate）。
var allPairs = &PairConfig{Version: 1, Scout: true, Reviewer: true, Architect: true}

func seedDefaultAgents(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "agents")
	writeAgentFile(t, dir, "scout.md", "---\nname: scout\ndescription: research\n---\nbody\n")
	writeAgentFile(t, dir, "scout-ds.md", "---\nname: scout-ds\nbase: scout\nmodel: new-provider-2/deepseek-v4.1-flash\nthoughtLevel: max\n---\nbody\n")
	writeAgentFile(t, dir, "reviewer.md", "---\nname: reviewer\n---\nbody\n")
	writeAgentFile(t, dir, "reviewer-ds.md", "---\nname: reviewer-ds\nbase: reviewer\nmodel: new-provider-2/deepseek-v4.1-flash\n---\nbody\n")
	writeAgentFile(t, dir, "coder.md", "---\nname: coder\n---\nbody\n")
	return dir
}

func openTestSQLite(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	p := strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", "file:"+p+"?mode=rwc")
	if err != nil {
		t.Fatalf("打开测试 sqlite 失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestTwins(t *testing.T) {
	t.Run("目录不存在返回空map且无错", func(t *testing.T) {
		got, err := Twins(filepath.Join(t.TempDir(), "missing-agents"))
		if err != nil {
			t.Fatalf("目录不存在不应报错，得 %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("期望空 map，得 %#v", got)
		}
	})

	t.Run("正常base与跳过无base及畸形frontmatter", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		// 正常：带引号与行内注释
		writeAgentFile(t, dir, "scout-ds.md", "---\nname: \"scout-ds\" # comment\nbase: 'scout'\nmodel: new-provider-2/deepseek-v4.1-flash\n---\n")
		// 正常：UTF-8 BOM + CRLF + 缺 name 回退文件名
		writeAgentFile(t, dir, "architect-ds.md", "\uFEFF---\r\nbase: architect\r\nmodel: p/deepseek-v4.1-flash\r\n---\r\nbody\r\n")
		// 无 base：应跳过
		writeAgentFile(t, dir, "scout.md", "---\nname: scout\n---\n")
		writeAgentFile(t, dir, "README.md", "# agents readme\nno frontmatter\n")
		// 畸形：未闭合 frontmatter
		writeAgentFile(t, dir, "broken-unclosed.md", "---\nname: broken\nbase: scout\nno closing fence\n")
		// 畸形：空 base
		writeAgentFile(t, dir, "empty-base.md", "---\nname: empty-base\nbase:   \n---\n")
		// 畸形：自引用
		writeAgentFile(t, dir, "self.md", "---\nname: self\nbase: self\n---\n")
		// 畸形：路径穿越 base
		writeAgentFile(t, dir, "traversal.md", "---\nname: bad\nbase: ../escape\n---\n")
		// 无 model 的副本：应忽略（防 DS 豁免失效）
		writeAgentFile(t, dir, "scout-nomodel.md", "---\nname: scout-nomodel\nbase: scout\n---\n")
		// 同 base 第二副本（有 model）：应排在 -ds 之后
		writeAgentFile(t, dir, "scout-alt.md", "---\nname: scout-alt\nbase: scout\nmodel: p/alt-model\n---\n")
		// 非 md 与子目录：应跳过
		writeAgentFile(t, dir, "notes.txt", "---\nname: notes\nbase: coder\n---\n")
		if err := os.MkdirAll(filepath.Join(dir, "subdir.md"), 0o755); err != nil {
			t.Fatal(err)
		}

		got, err := Twins(dir)
		if err != nil {
			t.Fatalf("Twins 返回意外错误: %v", err)
		}
		if len(got) != 2 ||
			len(got["scout"]) != 2 || got["scout"][0] != "scout-ds" || got["scout"][1] != "scout-alt" ||
			len(got["architect"]) != 1 || got["architect"][0] != "architect-ds" {
			t.Fatalf("期望 {scout:[scout-ds scout-alt], architect:[architect-ds]}，得 %#v", got)
		}
	})
}

func TestTwinModelAndExtractModelID(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"new-provider-2/deepseek-v4.1-flash", "deepseek-v4.1-flash"},
		{"a/b/c/model-x", "model-x"},
		{"GLM-5.4", "GLM-5.4"},
		{"provider/", ""},
		{"   ", ""},
	}
	for _, c := range cases {
		if got := ExtractModelID(c.in); got != c.want {
			t.Errorf("ExtractModelID(%q)=%q，期望 %q", c.in, got, c.want)
		}
	}

	dir := seedDefaultAgents(t)
	if got := TwinModel(dir, "scout-ds"); got != "deepseek-v4.1-flash" {
		t.Fatalf("TwinModel(scout-ds)=%q，期望 deepseek-v4.1-flash", got)
	}
	if got := TwinModel(dir, "scout"); got != "" {
		t.Fatalf("无 model 字段应返回空串，得 %q", got)
	}
	if got := TwinModel(dir, "nonexistent"); got != "" {
		t.Fatalf("不存在的副本应返回空串，得 %q", got)
	}
	if got := TwinModel(dir, "../escape"); got != "" {
		t.Fatalf("非法副本名应返回空串，得 %q", got)
	}
	// 文件名与 frontmatter name 不一致时的兜底解析
	writeAgentFile(t, dir, "alias-file.md", "---\nname: custom-ds\nbase: custom\nmodel: p/m-alt\n---\n")
	if got := TwinModel(dir, "custom-ds"); got != "m-alt" {
		t.Fatalf("name 与文件名不同时兜底期望 m-alt，得 %q", got)
	}
}

func TestQueryMainModel(t *testing.T) {
	t.Run("有行取最新completed的main_turn", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "db.sqlite")
		db := openTestSQLite(t, dbPath)
		_, err := db.Exec(`CREATE TABLE model_usage (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			query_source TEXT NOT NULL,
			provider_id TEXT NOT NULL,
			model_id TEXT NOT NULL,
			status TEXT NOT NULL,
			started_at INTEGER NOT NULL
		)`)
		if err != nil {
			t.Fatal(err)
		}
		rows := [][]any{
			{"u1", "sess_1", "main_turn", "p1", "old-model", "completed", int64(1000)},
			{"u2", "sess_1", "main_turn", "p1", "GLM-5.4", "completed", int64(2000)},
			// 更新但不是 completed，不能选中
			{"u3", "sess_1", "main_turn", "p1", "in-flight-model", "running", int64(3000)},
			// 更新但不是 main_turn，不能选中
			{"u4", "sess_1", "subagent", "p2", "deepseek-v4.1-flash", "completed", int64(4000)},
			// 其他会话，不能选中
			{"u5", "sess_2", "main_turn", "p2", "other-model", "completed", int64(5000)},
		}
		for _, r := range rows {
			if _, err := db.Exec(`INSERT INTO model_usage VALUES (?,?,?,?,?,?,?)`, r...); err != nil {
				t.Fatal(err)
			}
		}
		if got := QueryMainModel(dbPath, "sess_1"); got != "GLM-5.4" {
			t.Fatalf("期望 GLM-5.4，得 %q", got)
		}
		if got := QueryMainModel(dbPath, "sess_unknown"); got != "" {
			t.Fatalf("无行会话期望空串，得 %q", got)
		}
	})

	t.Run("表不存在返回空串", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "empty.sqlite")
		db := openTestSQLite(t, dbPath)
		if _, err := db.Exec(`CREATE TABLE dummy (id TEXT PRIMARY KEY)`); err != nil {
			t.Fatal(err)
		}
		if got := QueryMainModel(dbPath, "sess_1"); got != "" {
			t.Fatalf("表不存在期望空串，得 %q", got)
		}
	})

	t.Run("库缺失或参数空返回空串", func(t *testing.T) {
		if got := QueryMainModel(filepath.Join(t.TempDir(), "nope.sqlite"), "sess_1"); got != "" {
			t.Fatalf("库缺失期望空串，得 %q", got)
		}
		if got := QueryMainModel("", "sess_1"); got != "" {
			t.Fatalf("空路径期望空串，得 %q", got)
		}
	})
}

func TestCheckBranches(t *testing.T) {
	baseTime := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("非源代理零写入", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		got := Check("sess_1", "coder", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   30 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != "" {
			t.Fatalf("非源代理应静默，得 %q", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatalf("非源代理不应写状态文件，stat err=%v", err)
		}
	})

	t.Run("副本代理只写dispatch且静默", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		got := Check("sess_1", "scout-ds", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			Now:           func() time.Time { return baseTime },
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != "" {
			t.Fatalf("副本代理应静默，得 %q", got)
		}
		recs, err := readRecords(statePath)
		if err != nil || len(recs) != 1 || recs[0].Agent != "scout-ds" || recs[0].Kind != KindDispatch {
			t.Fatalf("副本代理应写一条 dispatch，得 recs=%#v err=%v", recs, err)
		}
	})

	t.Run("DS主会话豁免且不轮询", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		var sleeps int32
		got := Check("sess_ds", "scout", Options{
			AgentsDir:    agentsDir,
			Pairs:        allPairs,
			StatePath:    statePath,
			Now:          func() time.Time { return baseTime },
			Sleep:        func(time.Duration) { atomic.AddInt32(&sleeps, 1) },
			PollInterval: 10 * time.Millisecond,
			PollTimeout:  50 * time.Millisecond,
			// 刻意不同大小写，验证不分大小写比较
			MainModelFunc: func(_, _ string) string { return "DeepSeek-V4.1-Flash" },
		})
		if got != "" {
			t.Fatalf("DS 主会话应豁免静默，得 %q", got)
		}
		if atomic.LoadInt32(&sleeps) != 0 {
			t.Fatalf("DS 主会话豁免不应轮询，sleep 次数=%d", sleeps)
		}
	})

	t.Run("主会话模型未知静默", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		got := Check("sess_unk", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   30 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "" },
		})
		if got != "" {
			t.Fatalf("未知主会话模型应静默，得 %q", got)
		}
	})

	t.Run("窗口内已有副本发成对提醒", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		// 预先在 60s 前写一条副本 dispatch
		if err := appendRecord(statePath, StateRecord{
			Ts:      baseTime.Add(-60 * time.Second).UnixMilli(),
			Session: "sess_1",
			Agent:   "scout-ds",
			Kind:    KindDispatch,
		}); err != nil {
			t.Fatal(err)
		}
		var sleeps int32
		got := Check("sess_1", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			Now:           func() time.Time { return baseTime },
			Sleep:         func(time.Duration) { atomic.AddInt32(&sleeps, 1) },
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   50 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != FormatPairedReminder("scout", "scout-ds") {
			t.Fatalf("窗口内已有副本应发成对提醒，得 %q", got)
		}
		if atomic.LoadInt32(&sleeps) != 0 {
			t.Fatalf("窗口内已命中不应轮询，sleep 次数=%d", sleeps)
		}
		recs, err := readRecords(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) != 3 || recs[2].Session != "sess_1" || recs[2].Agent != "scout" || recs[2].Kind != "paired" || recs[2].Ts != baseTime.UnixMilli() {
			t.Fatalf("状态文件应含 (sess_1, scout, paired) 末行记录，得 %#v", recs)
		}
	})

	t.Run("轮询中出现副本即成对提醒", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		// 45ms 后模拟并发的第二个 hook 进程写入副本 dispatch
		go func() {
			time.Sleep(45 * time.Millisecond)
			_ = Check("sess_race", "scout-ds", Options{
				AgentsDir:     agentsDir,
				Pairs:         allPairs,
				StatePath:     statePath,
				MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
			})
		}()
		start := time.Now()
		got := Check("sess_race", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			PollInterval:  15 * time.Millisecond,
			PollTimeout:   500 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		elapsed := time.Since(start)
		if got != FormatPairedReminder("scout", "scout-ds") {
			t.Fatalf("轮询期间出现副本应发成对提醒，得 %q", got)
		}
		if elapsed >= 400*time.Millisecond {
			t.Fatalf("副本出现后应尽早退出轮询，实耗 %v", elapsed)
		}
		recs, err := readRecords(statePath)
		if err != nil {
			t.Fatal(err)
		}
		paired := false
		for _, r := range recs {
			if r.Session == "sess_race" && r.Agent == "scout" && r.Kind == "paired" && r.Ts > 0 {
				paired = true
			}
		}
		if !paired {
			t.Fatalf("状态文件应含 (sess_race, scout, paired) 记录，得 %#v", recs)
		}
	})

	t.Run("全无副本返回提醒且满足注入契约与状态留痕", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		// 窗口外（200s 前）的旧副本记录不应算本次合规
		if err := appendRecord(statePath, StateRecord{
			Ts:      baseTime.Add(-200 * time.Second).UnixMilli(),
			Session: "sess_miss",
			Agent:   "scout-ds",
			Kind:    KindDispatch,
		}); err != nil {
			t.Fatal(err)
		}
		now := baseTime
		got := Check("sess_miss", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			Now:           func() time.Time { return now },
			Sleep:         func(d time.Duration) { now = now.Add(d) },
			PollInterval:  250 * time.Millisecond,
			PollTimeout:   750 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		want := FormatReminder("scout", "scout-ds")
		if got != want {
			t.Fatalf("提醒文案不符:\n得 %q\n要 %q", got, want)
		}
		if !strings.Contains(got, "scout") || !strings.Contains(got, "scout-ds") {
			t.Fatalf("文案须含源名与副本名，得 %q", got)
		}
		// 注入契约：单行、禁出现时间数字/「新开会话」/「上下文水位」
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("文案须单行，得 %q", got)
		}
		for _, bad := range []string{"新开会话", "上下文水位"} {
			if strings.Contains(got, bad) {
				t.Fatalf("文案违背注入契约（含 %q）: %q", bad, got)
			}
		}
		for _, r := range got {
			if unicode.IsDigit(r) {
				t.Fatalf("文案违背注入契约（含数字 %q）: %q", r, got)
			}
		}
		// 核对 JSONL 状态记录形态（ts/session/agent/kind）
		raw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 3 {
			t.Fatalf("期望 3 行记录（旧副本+本次dispatch+reminded），得 %d:\n%s", len(lines), raw)
		}
		var last StateRecord
		if err := json.Unmarshal([]byte(lines[2]), &last); err != nil {
			t.Fatalf("末行非合法 JSON: %v", err)
		}
		if last.Session != "sess_miss" || last.Agent != "scout" || last.Kind != KindReminded || last.Ts <= 0 {
			t.Fatalf("末行 reminded 字段不符: %+v", last)
		}
	})

	t.Run("600秒内去重与跨源跨会话及窗外再提醒", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		now := baseTime
		opts := func() Options {
			return Options{
				AgentsDir:     agentsDir,
				Pairs:         allPairs,
				StatePath:     statePath,
				Now:           func() time.Time { return now },
				Sleep:         func(d time.Duration) { now = now.Add(d) },
				PollInterval:  10 * time.Millisecond,
				PollTimeout:   20 * time.Millisecond,
				MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
			}
		}
		// 首次：提醒
		if got := Check("sess_dedup", "scout", opts()); got == "" {
			t.Fatal("首次单派 scout 应提醒")
		}
		// 300s 后同 (session, scout)：去重静默
		now = baseTime.Add(300 * time.Second)
		if got := Check("sess_dedup", "scout", opts()); got != "" {
			t.Fatalf("600s 内同 (session, scout) 应去重静默，得 %q", got)
		}
		// 同 session 不同源代理 reviewer：独立去重，应提醒
		if got := Check("sess_dedup", "reviewer", opts()); !strings.Contains(got, "reviewer-ds") {
			t.Fatalf("不同源代理 reviewer 应提醒，得 %q", got)
		}
		// 不同 session 同源代理 scout：独立去重，应提醒
		if got := Check("sess_other", "scout", opts()); !strings.Contains(got, "scout-ds") {
			t.Fatalf("不同 session 应提醒，得 %q", got)
		}
		// 605s 后同 (session, scout)：过冷却窗，再次提醒
		now = baseTime.Add(605 * time.Second)
		if got := Check("sess_dedup", "scout", opts()); !strings.Contains(got, "scout-ds") {
			t.Fatalf("超 600s 冷却窗应再次提醒，得 %q", got)
		}
	})

	t.Run("成对提醒冷却窗去重与跨源跨会话及窗外再提醒", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		now := baseTime
		opts := func() Options {
			return Options{
				AgentsDir:     agentsDir,
				Pairs:         allPairs,
				StatePath:     statePath,
				Now:           func() time.Time { return now },
				Sleep:         func(d time.Duration) { now = now.Add(d) },
				PollInterval:  10 * time.Millisecond,
				PollTimeout:   20 * time.Millisecond,
				MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
			}
		}
		// 预先写入三个会话的副本 dispatch，使后续 Check 走回看窗成对提醒分支
		for _, rec := range []StateRecord{
			{Ts: baseTime.UnixMilli(), Session: "sess_paired", Agent: "scout-ds", Kind: KindDispatch},
			{Ts: baseTime.UnixMilli(), Session: "sess_paired", Agent: "reviewer-ds", Kind: KindDispatch},
			{Ts: baseTime.UnixMilli(), Session: "sess_paired_other", Agent: "scout-ds", Kind: KindDispatch},
		} {
			if err := appendRecord(statePath, rec); err != nil {
				t.Fatal(err)
			}
		}
		// 首次：成对提醒
		if got := Check("sess_paired", "scout", opts()); got != FormatPairedReminder("scout", "scout-ds") {
			t.Fatalf("首次成对命中应发成对提醒，得 %q", got)
		}
		// 冷却窗内同 (session, scout)：去重静默
		if got := Check("sess_paired", "scout", opts()); got != "" {
			t.Fatalf("冷却窗内同 (session, scout) 应去重静默，得 %q", got)
		}
		// 同 session 不同源 reviewer：独立去重，应成对提醒
		if got := Check("sess_paired", "reviewer", opts()); got != FormatPairedReminder("reviewer", "reviewer-ds") {
			t.Fatalf("不同源 reviewer 应成对提醒，得 %q", got)
		}
		// 不同 session 同源 scout：独立去重，应成对提醒
		if got := Check("sess_paired_other", "scout", opts()); got != FormatPairedReminder("scout", "scout-ds") {
			t.Fatalf("不同 session 应成对提醒，得 %q", got)
		}
		// 冷却窗外同 (sess_paired, scout)：补一条窗内副本记录后应再次成对提醒
		now = baseTime.Add(RemindCooldown + 5*time.Second)
		if err := appendRecord(statePath, StateRecord{
			Ts:      now.UnixMilli(),
			Session: "sess_paired",
			Agent:   "scout-ds",
			Kind:    KindDispatch,
		}); err != nil {
			t.Fatal(err)
		}
		if got := Check("sess_paired", "scout", opts()); got != FormatPairedReminder("scout", "scout-ds") {
			t.Fatalf("超冷却窗应再次成对提醒，得 %q", got)
		}
	})

	t.Run("状态文件不可写时静默", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		// 传已存在的目录路径作为状态文件：OpenFile 必败（跨平台稳定）
		dirAsFile := t.TempDir()
		got := Check("sess_ro", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     dirAsFile,
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   20 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != "" {
			t.Fatalf("状态文件不可写应静默 fail-open，得 %q", got)
		}
	})

	t.Run("内部panic被recover兜成静默", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		got := Check("sess_panic", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			MainModelFunc: func(_, _ string) string { panic("boom") },
		})
		if got != "" {
			t.Fatalf("panic 应 recover 后静默，得 %q", got)
		}
	})
	t.Run("PreToolUse前置Record命中回看窗即成对提醒且非双派代理零写入", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		// 非双派代理 coder：Record 零写入
		coderState := filepath.Join(t.TempDir(), StateFileName)
		Record("sess_pre", "coder", Options{AgentsDir: agentsDir, StatePath: coderState, Pairs: allPairs})
		if _, err := os.Stat(coderState); !os.IsNotExist(err) {
			t.Fatalf("非双派代理 Record 不应创建状态文件，stat err=%v", err)
		}
		// blocking 模式：PreToolUse 先落盘 scout-ds，随后 PostToolUse Check(scout) 须瞬间发成对提醒
		statePath := filepath.Join(t.TempDir(), StateFileName)
		Record("sess_pre", "scout-ds", Options{AgentsDir: agentsDir, StatePath: statePath, Pairs: allPairs})
		start := time.Now()
		got := Check("sess_pre", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     statePath,
			PollInterval:  250 * time.Millisecond,
			PollTimeout:   2500 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		elapsed := time.Since(start)
		if got != FormatPairedReminder("scout", "scout-ds") {
			t.Fatalf("前置 Record 后 Check 应发成对提醒，得 %q", got)
		}
		if elapsed >= 200*time.Millisecond {
			t.Fatalf("前置 Record 命中回看窗应瞬间返回，实耗 %v", elapsed)
		}
	})

	t.Run("多副本排序优先-ds且派发任一副本均合规豁免", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		writeAgentFile(t, agentsDir, "scout-alt.md", "---\nname: scout-alt\nbase: scout\nmodel: p/alt-model\n---\nbody\n")
		// 单派 scout：提醒优先取 scout-ds
		state1 := filepath.Join(t.TempDir(), StateFileName)
		now := baseTime
		got := Check("sess_multi_1", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     state1,
			Now:           func() time.Time { return now },
			Sleep:         func(d time.Duration) { now = now.Add(d) },
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   20 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != FormatReminder("scout", "scout-ds") {
			t.Fatalf("多副本提醒应优先取 scout-ds，得 %q", got)
		}
		// 派发 scout-alt 后再派 scout：成对提醒，命中的副本为 scout-alt
		state2 := filepath.Join(t.TempDir(), StateFileName)
		Record("sess_multi_2", "scout-alt", Options{
			AgentsDir: agentsDir,
			Pairs:     allPairs,
			StatePath: state2,
			Now:       func() time.Time { return baseTime },
		})
		got2 := Check("sess_multi_2", "scout", Options{
			AgentsDir:     agentsDir,
			Pairs:         allPairs,
			StatePath:     state2,
			Now:           func() time.Time { return baseTime },
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   20 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got2 != FormatPairedReminder("scout", "scout-alt") {
			t.Fatalf("派发 scout-alt 后应发成对提醒（命中副本 scout-alt），得 %q", got2)
		}
	})
}

// TestPairGate 覆盖三源开关门控（2026-12-02）：默认关零副作用、单源开启只
// 作用该源、Pairs=nil 保持库独立可用性（旧行为全开）。
func TestPairGate(t *testing.T) {
	baseTime := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("配置全关时Check空且状态文件不存在Record零写入", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		off := &PairConfig{}
		got := Check("sess_off", "scout", Options{
			AgentsDir:     agentsDir,
			StatePath:     statePath,
			Pairs:         off,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != "" {
			t.Fatalf("全关时 Check 应静默，得 %q", got)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatalf("全关时 Check 不应创建状态文件，stat err=%v", err)
		}
		// 副本代理同样被门控（Record 零写入）。
		Record("sess_off", "scout-ds", Options{AgentsDir: agentsDir, StatePath: statePath, Pairs: off})
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatalf("全关时 Record 不应创建状态文件，stat err=%v", err)
		}
	})

	t.Run("只开scout时scout提醒reviewer静默", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		onlyScout := &PairConfig{Scout: true}
		now := baseTime
		opts := func(sp string) Options {
			return Options{
				AgentsDir:     agentsDir,
				StatePath:     sp,
				Pairs:         onlyScout,
				Now:           func() time.Time { return now },
				Sleep:         func(d time.Duration) { now = now.Add(d) },
				PollInterval:  10 * time.Millisecond,
				PollTimeout:   20 * time.Millisecond,
				MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
			}
		}
		got := Check("sess_only", "scout", opts(filepath.Join(t.TempDir(), StateFileName)))
		if got != FormatReminder("scout", "scout-ds") {
			t.Fatalf("只开 scout 时 scout 应提醒，得 %q", got)
		}
		reviewerState := filepath.Join(t.TempDir(), StateFileName)
		if got := Check("sess_only", "reviewer", opts(reviewerState)); got != "" {
			t.Fatalf("只开 scout 时 reviewer 应静默，得 %q", got)
		}
		if got := Check("sess_only", "reviewer-ds", opts(reviewerState)); got != "" {
			t.Fatalf("只开 scout 时 reviewer 副本应静默，得 %q", got)
		}
		if _, err := os.Stat(reviewerState); !os.IsNotExist(err) {
			t.Fatalf("未开启的 reviewer 不应创建状态文件，stat err=%v", err)
		}
		// 开启源的副本 Record 正常落盘。
		scoutState := filepath.Join(t.TempDir(), StateFileName)
		Record("sess_only", "scout-ds", Options{AgentsDir: agentsDir, StatePath: scoutState, Pairs: onlyScout})
		if recs, err := readRecords(scoutState); err != nil || len(recs) != 1 || recs[0].Agent != "scout-ds" {
			t.Fatalf("开启源的副本应正常落盘，得 recs=%#v err=%v", recs, err)
		}
	})

	t.Run("Pairs为nil保持未配置全开", func(t *testing.T) {
		agentsDir := seedDefaultAgents(t)
		statePath := filepath.Join(t.TempDir(), StateFileName)
		now := baseTime
		got := Check("sess_legacy", "scout", Options{
			AgentsDir:     agentsDir,
			StatePath:     statePath,
			Now:           func() time.Time { return now },
			Sleep:         func(d time.Duration) { now = now.Add(d) },
			PollInterval:  10 * time.Millisecond,
			PollTimeout:   20 * time.Millisecond,
			MainModelFunc: func(_, _ string) string { return "GLM-5.4" },
		})
		if got != FormatReminder("scout", "scout-ds") {
			t.Fatalf("Pairs=nil 应保持旧行为（提醒），得 %q", got)
		}
	})
}

func TestReadRecordsTailRead(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), StateFileName)
	f, err := os.Create(statePath)
	if err != nil {
		t.Fatal(err)
	}
	// 写入 >300KB 历史脏/旧行（超过 maxStateReadBytes=256KB）
	junkLine := strings.Repeat("x", 1023) + "\n"
	for i := 0; i < 310; i++ {
		if _, err := f.WriteString(junkLine); err != nil {
			t.Fatal(err)
		}
	}
	want := StateRecord{Ts: 1700000000000, Session: "sess_tail", Agent: "scout-ds", Kind: KindDispatch}
	b, _ := json.Marshal(want)
	if _, err := f.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	recs, err := readRecords(statePath)
	if err != nil {
		t.Fatalf("尾读不应报错: %v", err)
	}
	if len(recs) != 1 || recs[0] != want {
		t.Fatalf("尾读期望读到末尾有效记录 %+v，得 %+v", want, recs)
	}
}

func TestFormatPairedReminder(t *testing.T) {
	t.Run("注入契约", func(t *testing.T) {
		got := FormatPairedReminder("scout", "scout-ds")
		want := "【zb 双派】scout 与 scout-ds 已同轮派出。两份结果回来后先对照：结论一致直接采用；若结论或严重度有实质分歧（如一份说通过、另一份说必须修），只针对分歧点派一轮只读短复核（带双方相反结论与证据查证），不要整份重跑。"
		if got != want {
			t.Fatalf("成对提醒文案不符:\n得 %q\n要 %q", got, want)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("文案须单行，得 %q", got)
		}
		for _, bad := range []string{"新开会话", "上下文水位"} {
			if strings.Contains(got, bad) {
				t.Fatalf("文案违背注入契约（含 %q）: %q", bad, got)
			}
		}
		for _, r := range got {
			if unicode.IsDigit(r) {
				t.Fatalf("文案违背注入契约（含数字 %q）: %q", r, got)
			}
		}
		for _, k := range []string{"scout", "scout-ds", "分歧", "短复核"} {
			if !strings.Contains(got, k) {
				t.Fatalf("文案须含 %q，得 %q", k, got)
			}
		}
	})
}

func TestConstantsAndPaths(t *testing.T) {
	if KindPaired != "paired" {
		t.Fatalf("KindPaired=%q，期望 paired", KindPaired)
	}
	if LookbackWindow != 180*time.Second {
		t.Fatalf("LookbackWindow=%v，期望 180s", LookbackWindow)
	}
	if RemindCooldown != 600*time.Second {
		t.Fatalf("RemindCooldown=%v，期望 600s", RemindCooldown)
	}
	if PollInterval != 250*time.Millisecond {
		t.Fatalf("PollInterval=%v，期望 250ms", PollInterval)
	}
	if PollTimeout != 2500*time.Millisecond {
		t.Fatalf("PollTimeout=%v，期望 2500ms", PollTimeout)
	}
	if DBBusyTimeoutMs != 300 {
		t.Fatalf("DBBusyTimeoutMs=%d，期望 300", DBBusyTimeoutMs)
	}
	// 预算对账：PostToolUse 注册 hookTimeoutMs=5000，轮询上限+只读 busy_timeout 须 <=3.5s 且 <5s
	totalBudget := PollTimeout + time.Duration(DBBusyTimeoutMs)*time.Millisecond
	if totalBudget > 3500*time.Millisecond || totalBudget >= 5000*time.Millisecond {
		t.Fatalf("PollTimeout+DBBusyTimeout=%v 超出预算（须 <=3.5s 且 <5s）", totalBudget)
	}
	dbDir := filepath.Join(t.TempDir(), "db")
	want := filepath.Join(filepath.Dir(dbDir), StateFileName)
	if got := StatePath(dbDir); got != want {
		t.Fatalf("StatePath(%q)=%q，期望 %q", dbDir, got, want)
	}
}
