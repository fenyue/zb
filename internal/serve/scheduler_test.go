// scheduler_test.go：内置调度器测试。
// 覆盖：①ParseSchedule 合法/非法表；②NextFire（当天未到/当天已过/恰好
// 等于/跨月跨年）；③补跑分支（已过今日触发点且无今日日报 → 立即执行）；
// ④真 serve.Run 集成——--schedule=当前时刻+3s 的临时实例到点触发注入的
// 记录 runner（验证传参窗口），stdin EOF 后干净退出；⑤Spec 空串禁用分支；
// ⑥runner 失败 fail-open（serve 不崩、退出码仍干净）；⑦ops tick（T4）：
// 到点触发/未到点/禁用/当日防重/运行中让路。
package serve

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zb/internal/analyze"
	"zb/internal/ops"
	"zb/internal/store"

	_ "modernc.org/sqlite" // 测试自建 mini fixture db
)

func TestParseSchedule(t *testing.T) {
	valid := []struct {
		spec    string
		h, m, s int
	}{
		{"08:30", 8, 30, 0},
		{"8:30", 8, 30, 0},
		{"00:00", 0, 0, 0},
		{"23:59", 23, 59, 0},
		{"08:30:05", 8, 30, 5},
		{"8:3:5", 8, 3, 5},
	}
	for _, v := range valid {
		h, m, s, err := ParseSchedule(v.spec)
		if err != nil || h != v.h || m != v.m || s != v.s {
			t.Errorf("ParseSchedule(%q) = (%d,%d,%d,%v)，want (%d,%d,%d,nil)",
				v.spec, h, m, s, err, v.h, v.m, v.s)
		}
	}
	invalid := []string{"", "25:00", "10:61", "10:30:60", "10", "10:30:45:00", "ab:cd", "-1:30", "08:-1"}
	for _, spec := range invalid {
		if _, _, _, err := ParseSchedule(spec); err == nil {
			t.Errorf("ParseSchedule(%q) 应报错", spec)
		}
	}
}

func TestNextFire(t *testing.T) {
	// 固定时区（UTC）避免测试机本地时区差异；NextFire 沿用入参时区。
	zone := time.UTC
	cases := []struct {
		now  time.Time
		hms  [3]int
		want time.Time
	}{
		// 当天未到：今天 08:30。
		{time.Date(2026, 9, 10, 6, 0, 0, 0, zone), [3]int{8, 30, 0},
			time.Date(2026, 9, 10, 8, 30, 0, 0, zone)},
		// 当天已过（含跨日）：次日 08:30。
		{time.Date(2026, 9, 10, 10, 0, 0, 0, zone), [3]int{8, 30, 0},
			time.Date(2026, 9, 11, 8, 30, 0, 0, zone)},
		// 恰好等于触发秒：严格晚于 now → 次日。
		{time.Date(2026, 9, 10, 8, 30, 0, 0, zone), [3]int{8, 30, 0},
			time.Date(2026, 9, 11, 8, 30, 0, 0, zone)},
		// 月份翻转。
		{time.Date(2026, 9, 30, 23, 59, 30, 0, zone), [3]int{23, 59, 0},
			time.Date(2026, 10, 1, 23, 59, 0, 0, zone)},
		// 年份翻转。
		{time.Date(2026, 12, 31, 23, 59, 59, 0, zone), [3]int{23, 59, 59},
			time.Date(2027, 1, 1, 23, 59, 59, 0, zone)},
		// 闰年 2 月。
		{time.Date(2028, 2, 28, 23, 0, 0, 0, zone), [3]int{23, 30, 0},
			time.Date(2028, 2, 28, 23, 30, 0, 0, zone)},
	}
	for _, c := range cases {
		got := NextFire(c.now, c.hms[0], c.hms[1], c.hms[2])
		if !got.Equal(c.want) {
			t.Errorf("NextFire(%v, %v) = %v, want %v", c.now, c.hms, got, c.want)
		}
	}
}

// startTestServe 拉起真 serve.Run：stdin 用 pipe（关闭写端=EOF 退出），
// 端口文件落临时目录，返回结束通道与 stdin 写端。
func startTestServe(t *testing.T, sched *Scheduler) (errC <-chan error, stdinW *os.File) {
	t.Helper()
	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	sched.DataDir = data
	if sched.Store == nil {
		sched.Store = s
	}
	portFile := filepath.Join(data, "zb.port")
	stdinR, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = stdinR
	t.Cleanup(func() { os.Stdin = oldStdin; s.Close() })
	ch := make(chan error, 1)
	go func() { ch <- Run(s, 0, portFile, sched, nil) }()
	return ch, w
}

// TestSchedulerFiresInServe：--schedule=当前时刻+3s（秒粒度）的临时 serve
// 实例，注入记录 runner，验证到点触发与窗口传参（昨天 00:00 → 执行时刻）。
func TestSchedulerFiresInServe(t *testing.T) {
	spec := time.Now().Add(3 * time.Second).Format("15:04:05")
	fired := make(chan analyze.Options, 1)
	sched := &Scheduler{Spec: spec, ZCodeDB: "test-unused",
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			select {
			case fired <- o:
			default:
			}
			return &analyze.Result{}, nil
		}}
	errC, stdinW := startTestServe(t, sched)

	select {
	case o := <-fired:
		if o.DataDir == "" || o.ZCodeDB != "test-unused" {
			t.Errorf("runner 传参不符: %+v", o)
		}
		if !o.Since.Equal(time.Date(o.Since.Year(), o.Since.Month(), o.Since.Day(), 0, 0, 0, 0, o.Since.Location())) {
			t.Errorf("Since 应为日界 00:00: %v", o.Since)
		}
		if !sameDate(o.Since, o.Until.AddDate(0, 0, -1)) {
			t.Errorf("Since 应为 Until 前一天: since=%v until=%v", o.Since, o.Until)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("到点未触发（15s）")
	}

	stdinW.Close() // stdin EOF → serve 退出
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("serve 退出应干净: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未随 stdin EOF 退出")
	}
}

func sameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// TestSchedulerDisabled：Spec 空串=禁用——runner 不被调用，serve 正常退出。
func TestSchedulerDisabled(t *testing.T) {
	fired := make(chan analyze.Options, 1)
	sched := &Scheduler{Spec: "",
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			fired <- o
			return &analyze.Result{}, nil
		}}
	errC, stdinW := startTestServe(t, sched)
	stdinW.Close()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("禁用分支 serve 应干净退出: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未随 stdin EOF 退出")
	}
	select {
	case o := <-fired:
		t.Fatalf("禁用分支不应触发 runner: %+v", o)
	default:
	}
}

// TestSchedulerFailOpen：runner 失败只记日志——serve 不崩，仍随 stdin EOF
// 干净退出（analyze 失败 fail-open 契约）。
func TestSchedulerFailOpen(t *testing.T) {
	spec := time.Now().Add(3 * time.Second).Format("15:04:05")
	fired := make(chan analyze.Options, 1)
	sched := &Scheduler{Spec: spec, ZCodeDB: "test-unused",
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			select {
			case fired <- o:
			default:
			}
			return nil, os.ErrInvalid // 模拟 analyze 失败
		}}
	errC, stdinW := startTestServe(t, sched)

	select {
	case <-fired: // 到点执行（失败路径也算触发）
	case <-time.After(15 * time.Second):
		t.Fatal("到点未触发（15s）")
	}
	stdinW.Close()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("runner 失败后 serve 应继续运行并干净退出: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runner 失败后 serve 未随 stdin EOF 退出（fail-open 被破坏）")
	}
}

// TestSchedulerCatchupAtStart：启动时已过今日触发点且无今日日报 → 立即
// 补跑一次。spec 固定 "00:00"（今天零点必在过去；唯一例外=恰好整点午夜
// 瞬时，sleep 越过后再开测）。
func TestSchedulerCatchupAtStart(t *testing.T) {
	if n := time.Now(); n.Hour() == 0 && n.Minute() == 0 && n.Second() == 0 {
		time.Sleep(1100 * time.Millisecond)
	}
	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fired := make(chan analyze.Options, 1)
	sched := &Scheduler{
		Spec:    "00:00",
		DataDir: data, Store: s, ZCodeDB: "test-unused",
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			fired <- o
			return &analyze.Result{}, nil
		},
	}
	stop := sched.Start()
	defer stop()

	select {
	case o := <-fired:
		if !sameDate(o.Since, o.Until.AddDate(0, 0, -1)) {
			t.Errorf("补跑窗口 Since 应为 Until 前一天: since=%v until=%v", o.Since, o.Until)
		}
		if o.DataDir != data {
			t.Errorf("DataDir 不符: %s", o.DataDir)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("补跑未触发（10s）")
	}
}

// TestSchedulerNoCatchupWhenReported：今日已有日报 → 不补跑（负向：短窗
// 口内 runner 不被调用）。
func TestSchedulerNoCatchupWhenReported(t *testing.T) {
	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertDailyReport(time.Now().Format("2006-01-02"), "{}"); err != nil {
		t.Fatal(err)
	}
	fired := make(chan analyze.Options, 1)
	sched := &Scheduler{
		Spec:    "00:00",
		DataDir: data, Store: s, ZCodeDB: "test-unused",
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			fired <- o
			return &analyze.Result{}, nil
		},
	}
	stop := sched.Start()
	defer stop()
	select {
	case o := <-fired:
		t.Fatalf("今日已有日报不应补跑: %+v", o)
	case <-time.After(500 * time.Millisecond):
	}
}

// TestStopJoinsRunningAnalyze（P2-4）：stop 必须 join——正在执行的 analyze
// 返回前 stop 不得返回（serve 退出路径先等它做完再关库）。Now 注入固定
// 时刻规避 00:00-01:00 的补跑边界，补跑分支立即触发 runner。
func TestStopJoinsRunningAnalyze(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	now := time.Now()
	noon := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
	sched := &Scheduler{
		Spec: "08:00",
		Now:  func() time.Time { return noon }, // 今日正午：08:00 已过 → 补跑；下次触发=明日 08:00
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return &analyze.Result{}, nil
		},
	}
	stop := sched.Start()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("补跑分支应立即触发 runner（5s）")
	}

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("runner 未返回时 stop 提前返回（未 join，关库可能撕裂进行中的写）")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("runner 返回后 stop 应在 5s 内返回")
	}
}

// ---- ops tick（T4；2026-09-14 起任务为进程内确定性引擎——零 key 零
// exec，断言载体从 fake Execer 计数改为 runs.jsonl 记录）----

// buildMiniZCodeDB 建空数据五表 mini db（verifySchema 过；SessionsSince
// 空窗口合法——scheduler 测试不关心导出内容）。
func buildMiniZCodeDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE model_usage(id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
			session_id TEXT, model_id TEXT, started_at INTEGER, input_tokens INTEGER, output_tokens INTEGER,
			cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
			turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`,
		`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`,
		`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
			tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
			exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	return path
}

// pricingOff 返回显式禁用价格刷新的配置指针（v14 返工 P0-2：调度测试
// 走 integrate 成功链会触发 6c 按缺省源真抓官方价格页——测试零真实
// 外呼，所有落 config 的用例统一带上）。
func pricingOff() *string {
	off := ""
	return &off
}

// newOpsSched 组装带 ops 的调度器（固定 Now + 假根 mini db + zkb fixture
// 库——integrate 确定性引擎数据源）。now 取"已过 08:00"的正午（到点/
// 错过补跑用例）。缺省只启用 integrate（08:00），tune 用例在返回后按需
// 覆盖 config。定义目录指向假根 fixture（不触真实 ~/.zcode/agents、
// ~/.agents/skills）。无 key（确定性引擎零 key 照跑）。
func newOpsSched(t *testing.T, now time.Time) (*Scheduler, ops.Dirs) {
	t.Helper()
	root := t.TempDir()
	dirs := ops.NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	agentsDir := filepath.Join(root, "agents")
	skillsDir := filepath.Join(root, "skills")
	for d, name := range map[string]string{agentsDir: "coder.md", skillsDir: "SKILL.md"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), []byte("# fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := buildMiniZCodeDB(t)
	// zkb fixture：db 子目录开库（integrate 引擎 DataDir=所在目录）。
	zkbDir := filepath.Join(root, "zkbdata")
	s, err := store.Open(zkbDir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := ops.SaveConfig(dirs, ops.Config{Tasks: []ops.TaskConfig{
		{Name: ops.TaskIntegrate, Enabled: true, Time: "08:00"},
	}, PricingSource: pricingOff()}); err != nil {
		t.Fatal(err)
	}
	runner := ops.NewRunner(dirs, dbPath)
	runner.Timeout = 5 * time.Second
	runner.AgentsDir, runner.SkillsDir = agentsDir, skillsDir
	runner.IndexDB = filepath.Join(zkbDir, "zkb-index.db")
	sched := &Scheduler{OpsRunner: runner, Now: func() time.Time { return now }}
	// runner 与 scheduler 同一时间源（经 sched.now 方法值间接引用，测试
	// 覆盖 sched.Now 后 runner 跟随）：否则 rec.Date 落真实日期、与判重
	// 日期跨日错位，防重用例在固定日期非当日运行时必挂。
	runner.Now = sched.now
	return sched, dirs
}

// taskRuns 过滤指定任务的 runs 记录。
func taskRuns(t *testing.T, dirs ops.Dirs, task string) []ops.Run {
	t.Helper()
	runs, err := ops.ListRuns(dirs)
	if err != nil {
		t.Fatal(err)
	}
	var out []ops.Run
	for _, r := range runs {
		if r.Task == task {
			out = append(out, r)
		}
	}
	return out
}

func TestOpsDue(t *testing.T) {
	zone := time.Now().Location()
	if opsDue(time.Date(2026, 9, 11, 7, 59, 0, 0, zone), 8, 0) {
		t.Fatal("未到点应 false")
	}
	if !opsDue(time.Date(2026, 9, 11, 8, 0, 0, 0, zone), 8, 0) {
		t.Fatal("恰好到点应 true")
	}
	if !opsDue(time.Date(2026, 9, 11, 23, 0, 0, 0, zone), 8, 0) {
		t.Fatal("已错过应 true（补跑语义）")
	}
}

func TestOpsTickFiresWhenDue(t *testing.T) {
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	sched, dirs := newOpsSched(t, noon)
	sched.opsTick()
	if got := taskRuns(t, dirs, ops.TaskIntegrate); len(got) != 1 || got[0].Status != "success" {
		t.Fatalf("到点（08:00 已过）应触发一次且成功: %+v", got)
	}
	// 当日已落记录 → 第二次 tick 防重。
	sched.opsTick()
	if got := taskRuns(t, dirs, ops.TaskIntegrate); len(got) != 1 {
		t.Fatalf("当日防重失败: %+v", got)
	}
}

func TestOpsTickNotDue(t *testing.T) {
	dawn := time.Date(2026, 9, 11, 6, 0, 0, 0, time.Local) // 08:00 未到
	sched, dirs := newOpsSched(t, dawn)
	sched.opsTick()
	if runs, _ := ops.ListRuns(dirs); len(runs) != 0 {
		t.Fatalf("未到点不应触发: %+v", runs)
	}
}

func TestOpsTickDisabled(t *testing.T) {
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	sched, dirs := newOpsSched(t, noon)
	if err := ops.SaveConfig(dirs, ops.Config{Tasks: []ops.TaskConfig{
		{Name: ops.TaskIntegrate, Enabled: false, Time: "08:00"},
	}, PricingSource: pricingOff()}); err != nil {
		t.Fatal(err)
	}
	sched.opsTick()
	if runs, _ := ops.ListRuns(dirs); len(runs) != 0 {
		t.Fatalf("禁用不应触发（也不记 blocked）: %+v", runs)
	}
}

// TestOpsTickYieldsToRunning 已删除：确定性引擎毫秒级完成，无可靠窗口
// 制造 Running 状态（Execer 注入点退役）；opsTick 的 Running 让路判断
// 为 3 行直查，单坑语义由 ops 包 TestRunnerConcurrentGuard 直测。

// TestOpsTickWorksWithEmptySpec：Spec 空串（analyze 禁用）时 ops tick 仍
// 工作——回归 P1-4：serve.Run 曾以 sched.Spec != "" 挡住整个调度启动，
// --schedule "" 下 ops 定时哑火。
func TestOpsTickWorksWithEmptySpec(t *testing.T) {
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	sched, dirs := newOpsSched(t, noon)
	if sched.Spec != "" {
		t.Fatalf("前置失败：Spec 应为空串，得 %q", sched.Spec)
	}
	sched.opsTick()
	if got := taskRuns(t, dirs, ops.TaskIntegrate); len(got) != 1 {
		t.Fatalf("Spec 空串时到点 ops tick 应触发: %+v", got)
	}
}

// TestOpsTickMultiTaskSeparateTimes：双任务不同时刻（integrate 08:00 /
// tune 12:00），推进式 Now——各自到点触发恰好一次，先跑的不挡后到点的
// （任务维度防重，领域致命项 4）；tune 引擎确定性产建议+报告（success）。
func TestOpsTickMultiTaskSeparateTimes(t *testing.T) {
	morning := time.Date(2026, 9, 11, 7, 0, 0, 0, time.Local)
	sched, dirs := newOpsSched(t, morning)
	if err := ops.SaveConfig(dirs, ops.Config{Tasks: []ops.TaskConfig{
		{Name: ops.TaskIntegrate, Enabled: true, Time: "08:00"},
		{Name: ops.TaskTune, Enabled: true, Time: "12:00"},
	}, PricingSource: pricingOff()}); err != nil {
		t.Fatal(err)
	}
	cur := morning
	sched.Now = func() time.Time { return cur }

	sched.opsTick() // 07:00：均未到点
	if runs, _ := ops.ListRuns(dirs); len(runs) != 0 {
		t.Fatalf("未到点不应触发: %+v", runs)
	}
	cur = morning.Add(4 * time.Hour) // 11:00：integrate due
	sched.opsTick()
	if got := taskRuns(t, dirs, ops.TaskIntegrate); len(got) != 1 {
		t.Fatalf("integrate 到点应触发一次: %+v", got)
	}
	sched.opsTick() // 同时刻重复 tick：integrate 当日防重
	if got := taskRuns(t, dirs, ops.TaskIntegrate); len(got) != 1 {
		t.Fatalf("integrate 当日防重失败: %+v", got)
	}

	cur = morning.Add(6 * time.Hour) // 13:00：tune 亦 due（integrate 已跑不挡）
	sched.opsTick()
	tuneRuns := taskRuns(t, dirs, ops.TaskTune)
	if len(tuneRuns) != 1 || tuneRuns[0].Status != "success" {
		t.Fatalf("tune 到点应确定性成功: %+v", tuneRuns)
	}
	// 引擎产物：建议文件+报告落盘；确定性 tune 不再快照。
	if _, err := os.Stat(ops.SuggestPath(dirs, cur.Format("2006-01-02"))); err != nil {
		t.Fatalf("tune 建议文件未产出: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirs.Reports, ops.TaskTune+"-"+cur.Format("2006-01-02")+".html")); err != nil {
		t.Fatalf("tune 报告未产出: %v", err)
	}
	snaps, err := filepath.Glob(filepath.Join(dirs.Backup, "tune-*"))
	if err != nil || len(snaps) != 0 {
		t.Fatalf("确定性 tune 不得产生快照: %v err=%v", snaps, err)
	}
	sched.opsTick() // success 也算当日已处理（防每分钟重试风暴）
	if got := taskRuns(t, dirs, ops.TaskTune); len(got) != 1 {
		t.Fatalf("tune 应当日防重: %+v", got)
	}
}

// TestOpsTickMultiTaskSameTickSerial：双任务同一时刻 due：同一 tick 内
// 串行挨个跑（Run 同步返回后占坑复位——第二个照常执行而非 conflict，
// 即串行而非互斥的证据）。
func TestOpsTickMultiTaskSameTickSerial(t *testing.T) {
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	sched, dirs := newOpsSched(t, noon)
	if err := ops.SaveConfig(dirs, ops.Config{Tasks: []ops.TaskConfig{
		{Name: ops.TaskIntegrate, Enabled: true, Time: "08:00"},
		{Name: ops.TaskTune, Enabled: true, Time: "08:00"},
	}, PricingSource: pricingOff()}); err != nil {
		t.Fatal(err)
	}
	sched.opsTick()
	runs, _ := ops.ListRuns(dirs)
	if len(runs) != 2 {
		t.Fatalf("同 tick 双任务应各落一条记录: %+v", runs)
	}
	// Normalize 后遍历序恒 integrate→tune。
	if runs[0].Task != ops.TaskIntegrate || runs[1].Task != ops.TaskTune {
		t.Fatalf("应先 integrate 后 tune: %+v", runs)
	}
	if runs[1].Status != "success" {
		t.Fatalf("tune 应 success（确定性引擎）而非 conflict: %+v", runs[1])
	}
}

// ---- incr tick（P5）----

// insertModelUsage 往 mini db 插一条 model_usage 行（ts epoch 毫秒）。
func insertModelUsage(t *testing.T, dbPath, id string, ts int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,
		session_id,model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
		cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
		VALUES(?,?,1,'sess_incr','GLM-5.3',?,100,10,50,0,0,NULL,'completed',NULL,NULL)`,
		id, "req_"+id, ts); err != nil {
		t.Fatalf("插 model_usage: %v", err)
	}
}

// TestIncrTickFiresOnChange：空库不触发；新请求（MAX(started_at) 变化）
// 触发今日窗口增量（SkipCluster=true、Since=今日00:00、Until=now）；无
// 变化不重跑；再有新请求再触发（lastMaxStarted 游标推进）。
func TestIncrTickFiresOnChange(t *testing.T) {
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	dbPath := buildMiniZCodeDB(t)
	dataDir := t.TempDir()
	fired := make(chan analyze.Options, 4)
	sched := &Scheduler{
		ZCodeDB: dbPath, DataDir: dataDir,
		Now: func() time.Time { return now },
		IncrRunner: func(o analyze.Options) (*analyze.Result, error) {
			fired <- o
			return &analyze.Result{}, nil
		},
	}
	t.Cleanup(sched.CloseLatency) // 直调 incrTick 不走 Start 的 goroutine defer，防句柄泄漏
	// 空库（MAX=NULL）：不触发。
	sched.incrTick()
	select {
	case o := <-fired:
		t.Fatalf("空库不应触发增量: %+v", o)
	default:
	}
	// 新请求 → 触发，窗口/传参逐项断言。
	insertModelUsage(t, dbPath, "m1", now.Add(-time.Hour).UnixMilli())
	sched.incrTick()
	select {
	case o := <-fired:
		if !o.SkipCluster {
			t.Error("增量必须 SkipCluster=true（防 WindowCounts 膨胀）")
		}
		wantSince := time.Date(2026, 9, 11, 0, 0, 0, 0, time.Local)
		if !o.Since.Equal(wantSince) {
			t.Errorf("Since=%v want 今日00:00 %v", o.Since, wantSince)
		}
		if !o.Until.Equal(now) || !o.Until.After(o.Since) {
			t.Errorf("Until=%v want %v 且晚于 Since", o.Until, now)
		}
		if o.ZCodeDB != dbPath || o.DataDir != dataDir {
			t.Errorf("ZCodeDB/DataDir 传参不符: %s/%s", o.ZCodeDB, o.DataDir)
		}
	default:
		t.Fatal("新请求应触发增量（15s 内 tick 已直调）")
	}
	// 无变化：不重跑。
	sched.incrTick()
	select {
	case o := <-fired:
		t.Fatalf("无变化不应重跑: %+v", o)
	default:
	}
	// 又有新请求（MAX 变大）：再次触发。
	insertModelUsage(t, dbPath, "m2", now.Add(-30*time.Minute).UnixMilli())
	sched.incrTick()
	select {
	case <-fired:
	default:
		t.Fatal("再次有新请求应触发第二次增量")
	}
}

// TestIncrTickDBFailOpen：ZCode db 打不开（路径不存在）→ 只跳过本轮
// （fail-open，不 panic 不触发）。
func TestIncrTickDBFailOpen(t *testing.T) {
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	fired := make(chan analyze.Options, 1)
	sched := &Scheduler{
		ZCodeDB: filepath.Join(t.TempDir(), "no-such.sqlite"),
		Now:     func() time.Time { return now },
		IncrRunner: func(o analyze.Options) (*analyze.Result, error) {
			fired <- o
			return &analyze.Result{}, nil
		},
	}
	sched.incrTick()
	select {
	case o := <-fired:
		t.Fatalf("db 打不开应跳过本轮（fail-open）: %+v", o)
	default:
	}
}

// TestIncrStartStopJoin：IncrRunner 配置时 stop 须 join incrLoop。
func TestIncrStartStopJoin(t *testing.T) {
	dbPath := buildMiniZCodeDB(t)
	sched := &Scheduler{
		ZCodeDB: dbPath, DataDir: t.TempDir(),
		IncrRunner: func(o analyze.Options) (*analyze.Result, error) {
			return &analyze.Result{}, nil
		},
	}
	stop := sched.Start()
	stop() // 不挂死即 join 语义成立
}

// TestOpsStartStopJoin：OpsRunner 配置时 stop 须 join opsLoop（Spec 空串
// 也不影响 ops goroutine 的 join 语义）。
func TestOpsStartStopJoin(t *testing.T) {
	noon := time.Date(2026, 9, 11, 12, 0, 0, 0, time.Local)
	sched, _ := newOpsSched(t, noon)
	stop := sched.Start() // Spec 空串：analyze 禁用，ops 仍启动
	stop()
	if sched.OpsRunner.Running() {
		t.Fatal("stop 后不应有残留运行")
	}
}
