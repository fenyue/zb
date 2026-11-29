// config_test.go：ops 配置/密钥/游标/runs 记录持久化测试（假根 t.TempDir，
// 零真实环境）。
package ops

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"zb/internal/agent"
)

func testDirs(t *testing.T) Dirs {
	t.Helper()
	d := NewDirs(t.TempDir())
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestConfigRoundTrip(t *testing.T) {
	d := testDirs(t)
	// 文件不存在=缺省值（首次使用不是错误）。
	got, err := LoadConfig(d)
	if err != nil {
		t.Fatalf("缺省读: %v", err)
	}
	if !reflect.DeepEqual(got, DefaultConfig()) {
		t.Fatalf("缺省值不符: %+v", got)
	}
	cfg := Config{Tasks: []TaskConfig{
		{Name: TaskIntegrate, Enabled: true, Time: "09:30"},
		{Name: TaskTune, Enabled: false, Time: "22:00"},
	},
		Model: "prov/m9", BaseURL: "http://gw", MaxTurns: 12, BudgetTokens: 600000,
		DisallowedTools: []string{"Bash", "Edit"}, RepoDir: "E:/repo"}
	if err := SaveConfig(d, cfg); err != nil {
		t.Fatal(err)
	}
	got, err = LoadConfig(d)
	// Normalize 按 taskOrder 补 observe 默认 disabled 行（三任务恒存，
	// observe 默认关——与本测试「回读=Normalize 后形态」口径一致）。
	cfg.Tasks = append(cfg.Tasks, TaskConfig{Name: TaskObserve, Enabled: false, Time: DefaultTimeObserve})
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatalf("回读: %+v err=%v", got, err)
	}
	// 原子写不留临时残片。
	entries, _ := os.ReadDir(d.Root)
	for _, e := range entries {
		if len(e.Name()) > 0 && e.Name()[0] == '.' {
			t.Fatalf("残留临时文件: %s", e.Name())
		}
	}
	// 脏 JSON 报错且返回缺省值（fail-fast 但可重置）。
	if err := os.WriteFile(d.configPath(), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(d); err == nil {
		t.Fatal("脏配置应报错")
	}
}

// TestConfigDefaultsMerge：文件中留空/零值/缺键的字段回落缺省（「留空即
// 缺省」统一语义）；RepoDir 留空保持空（=自动探测，不填默认）。
func TestConfigDefaultsMerge(t *testing.T) {
	d := testDirs(t)
	if err := SaveConfig(d, Config{Tasks: []TaskConfig{
		{Name: TaskIntegrate, Time: "08:00"}, // tune 缺失：补默认行
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(d)
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != DefaultModel || got.BaseURL != DefaultBaseURL ||
		got.MaxTurns != DefaultMaxTurns || got.BudgetTokens != agent.DefaultBudgetTokens ||
		!reflect.DeepEqual(got.DisallowedTools, DefaultDisallowedTools) {
		t.Fatalf("零值字段应回落缺省: %+v", got)
	}
	if got.RepoDir != "" {
		t.Fatalf("探测型字段留空不应被填默认: %+v", got)
	}
	if it := got.Task(TaskIntegrate); it == nil || it.Time != "08:00" {
		t.Fatalf("integrate 已写时刻应保留: %+v", got.Tasks)
	}
	if tu := got.Task(TaskTune); tu == nil || tu.Enabled || tu.Time != DefaultTimeTune {
		t.Fatalf("tune 缺失应补默认行（disabled）: %+v", got.Tasks)
	}
	// 任务行 time 留空 → 回落该任务缺省时刻（UI 清空=恢复缺省）。
	if err := os.WriteFile(d.configPath(),
		[]byte(`{"tasks":[{"name":"tune","enabled":true}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err = LoadConfig(d); err != nil {
		t.Fatal(err)
	}
	if tu := got.Task(TaskTune); !tu.Enabled || tu.Time != DefaultTimeTune {
		t.Fatalf("tune 空 time 应回落缺省时刻: %+v", tu)
	}
	// 显式空串/0/null 同样回落（UI 清空输入=恢复缺省；tasks 缺失走旧格式
	// 迁移路径，公共字段回落语义不受影响）。
	if err := os.WriteFile(d.configPath(),
		[]byte(`{"model":"","base_url":"","max_turns":0,"budget_tokens":0,"disallowed_tools":null}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err = LoadConfig(d); err != nil || got.Model != DefaultModel ||
		got.BaseURL != DefaultBaseURL || got.MaxTurns != DefaultMaxTurns ||
		got.BudgetTokens != agent.DefaultBudgetTokens {
		t.Fatalf("显式零值应回落: %+v err=%v", got, err)
	}
	// 负 max_turns/budget_tokens 同样回落（runner 侧不信任负数）。
	if err := os.WriteFile(d.configPath(), []byte(`{"max_turns":-5,"budget_tokens":-1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err = LoadConfig(d); err != nil || got.MaxTurns != DefaultMaxTurns ||
		got.BudgetTokens != agent.DefaultBudgetTokens {
		t.Fatalf("负值应回落: %+v err=%v", got, err)
	}
	// 旧 config 的 zcode_cli 键：非严格 Unmarshal 静默忽略（零迁移）。
	if err := os.WriteFile(d.configPath(), []byte(`{"zcode_cli":"D:/z/zcode.cjs","max_turns":9}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err = LoadConfig(d); err != nil || got.MaxTurns != 9 {
		t.Fatalf("旧 zcode_cli 键应被忽略: %+v err=%v", got, err)
	}
}

// TestConfigLegacyMigration：旧平铺格式（顶层 enabled/time）读→迁移 tasks
// （integrate 值无损，领域致命项 5：升级不得静默禁用用户定时）→写回新
// 格式（顶层不再写旧键）→再读往返无损。
func TestConfigLegacyMigration(t *testing.T) {
	d := testDirs(t)
	legacy := `{"enabled":true,"time":"09:30","zcode_cli":"D:/z/zcode.cjs",` +
		`"model":"prov/m9","base_url":"http://gw","max_turns":12,` +
		`"disallowed_tools":["Bash","Edit"],"repo_dir":"E:/repo"}` // zcode_cli 旧键被忽略
	if err := os.WriteFile(d.configPath(), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(d)
	if err != nil {
		t.Fatalf("旧格式读: %v", err)
	}
	it := got.Task(TaskIntegrate)
	if it == nil || !it.Enabled || it.Time != "09:30" {
		t.Fatalf("旧 enabled/time 应无损映射 integrate: %+v", it)
	}
	if tu := got.Task(TaskTune); tu == nil || tu.Enabled {
		t.Fatalf("tune 应补默认 disabled 行: %+v", tu)
	}
	if got.Model != "prov/m9" ||
		got.BaseURL != "http://gw" || got.MaxTurns != 12 ||
		!reflect.DeepEqual(got.DisallowedTools, []string{"Bash", "Edit"}) ||
		got.RepoDir != "E:/repo" {
		t.Fatalf("公共字段应无损保留: %+v", got)
	}
	// 写回新格式：顶层不得再有 enabled/time 旧键。
	if err := SaveConfig(d, got); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(d.configPath())
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("写回应为合法 JSON: %v\n%s", err, raw)
	}
	if _, ok := top["enabled"]; ok {
		t.Fatalf("写回不得含顶层 enabled: %s", raw)
	}
	if _, ok := top["time"]; ok {
		t.Fatalf("写回不得含顶层 time: %s", raw)
	}
	// 再读：新格式往返无损。
	got2, err := LoadConfig(d)
	if err != nil || !reflect.DeepEqual(got, got2) {
		t.Fatalf("新格式往返: %+v vs %+v err=%v", got, got2, err)
	}
}

// TestConfigDefaultTasks：无配置文件时双任务均 disabled、默认时刻错开
// （领域致命项 6：单坑互斥下默认不撞点；key 未配前不跑）。
func TestConfigDefaultTasks(t *testing.T) {
	d := NewDirs(filepath.Join(t.TempDir(), "fresh")) // 不存在 config.json
	cfg, err := LoadConfig(d)
	if err != nil {
		t.Fatal(err)
	}
	it, tu := cfg.Task(TaskIntegrate), cfg.Task(TaskTune)
	if it == nil || tu == nil || it.Enabled || tu.Enabled {
		t.Fatalf("默认双任务应 disabled: %+v", cfg.Tasks)
	}
	if it.Time != DefaultTimeIntegrate || tu.Time != DefaultTimeTune || it.Time == tu.Time {
		t.Fatalf("默认时刻应错开: %+v", cfg.Tasks)
	}
}

// TestConfigUnknownTaskIgnored：tasks 中未知 name 的行被忽略（未来版本
// 任务名不破坏本版语义），已知行不受影响。
func TestConfigUnknownTaskIgnored(t *testing.T) {
	d := testDirs(t)
	raw := `{"tasks":[{"name":"future-task","enabled":true,"time":"01:00"},` +
		`{"name":"integrate","enabled":true,"time":"08:15"}]}`
	if err := os.WriteFile(d.configPath(), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(d)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Task("future-task") != nil {
		t.Fatalf("未知任务应被忽略: %+v", cfg.Tasks)
	}
	it := cfg.Task(TaskIntegrate)
	if it == nil || !it.Enabled || it.Time != "08:15" {
		t.Fatalf("integrate 行应原样保留: %+v", it)
	}
	if len(cfg.Tasks) != 3 { // integrate+tune+observe（future-task 被滤掉）
		t.Fatalf("任务数应恰为 3: %+v", cfg.Tasks)
	}
}

func TestSecretRoundTrip(t *testing.T) {
	d := testDirs(t)
	sec, err := LoadSecret(d)
	if err != nil || sec.APIKey != "" {
		t.Fatalf("缺省 secret: %+v err=%v", sec, err)
	}
	if err := SaveSecret(d, Secret{APIKey: "sk-test-123"}); err != nil {
		t.Fatal(err)
	}
	sec, err = LoadSecret(d)
	if err != nil || sec.APIKey != "sk-test-123" {
		t.Fatalf("回读: %+v err=%v", sec, err)
	}
	// 覆盖写（页面"输入即覆盖"语义）。
	if err := SaveSecret(d, Secret{APIKey: "sk-new"}); err != nil {
		t.Fatal(err)
	}
	if sec, _ = LoadSecret(d); sec.APIKey != "sk-new" {
		t.Fatalf("覆盖后: %+v", sec)
	}
}

func TestStateRoundTrip(t *testing.T) {
	d := testDirs(t)
	st, err := LoadState(d)
	if err != nil || st.LastSuccess != "" {
		t.Fatalf("缺省 state: %+v err=%v", st, err)
	}
	want := "2026-09-11 10:00"
	if err := SaveState(d, State{LastSuccess: want}); err != nil {
		t.Fatal(err)
	}
	if st, _ = LoadState(d); st.LastSuccess != want {
		t.Fatalf("回读: %+v", st)
	}
	if _, ok := ParseSince(want); !ok {
		t.Fatal("ParseSince 应接受 YYYY-MM-DD HH:MM")
	}
	if _, ok := ParseSince("garbage"); ok {
		t.Fatal("ParseSince 应拒绝非法串")
	}
	if _, ok := ParseSince(""); ok {
		t.Fatal("ParseSince 空串应返回 ok=false")
	}
}

func TestRunsAppendAndDedupe(t *testing.T) {
	d := testDirs(t)
	base := time.Date(2026, 9, 11, 10, 0, 2, 0, time.Local)
	mk := func(date, status string) Run {
		return Run{Date: date, Started: base.Format(StampSecond), Status: status}
	}
	if err := AppendRun(d, mk("2026-09-11", "blocked")); err != nil {
		t.Fatal(err)
	}
	if err := AppendRun(d, mk("2026-09-11", "success")); err != nil {
		t.Fatal(err)
	}
	if err := AppendRun(d, mk("2026-09-10", "success")); err != nil {
		t.Fatal(err)
	}
	runs, err := ListRuns(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 {
		t.Fatalf("应有 3 条记录，得 %d", len(runs))
	}
	if runs[0].Status != "blocked" || runs[2].Date != "2026-09-10" {
		t.Fatalf("顺序应保持追加序: %+v", runs)
	}
	if !HasRunOnDate(d, TaskIntegrate, "2026-09-11") {
		t.Fatal("当日有记录应判 true")
	}
	// 任务维度隔离（领域致命项 4）：旧行（无 task 字段）归 integrate，
	// 不得挡 tune；显式 task 行只挡同名任务。
	if HasRunOnDate(d, TaskTune, "2026-09-11") {
		t.Fatal("integrate 旧记录不应挡 tune")
	}
	if err := AppendRun(d, Run{Task: TaskTune, Date: "2026-09-11",
		Started: base.Format(StampSecond), Status: "success"}); err != nil {
		t.Fatal(err)
	}
	if !HasRunOnDate(d, TaskTune, "2026-09-11") {
		t.Fatal("tune 当日已跑应判 true")
	}
	if HasRunOnDate(d, TaskIntegrate, "2026-09-09") {
		t.Fatal("无记录日应判 false")
	}
	// 脏行跳过（fail-open：单行损坏不拖垮历史）。
	f, _ := os.OpenFile(d.runsPath(), os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("{broken\n\n")
	f.Close()
	runs, err = ListRuns(d)
	if err != nil || len(runs) != 4 {
		t.Fatalf("脏行后应仍读 4 条: %d err=%v", len(runs), err)
	}
	// 无 runs 文件=无记录（不报错）。
	if HasRunOnDate(NewDirs(filepath.Join(t.TempDir(), "x")), TaskIntegrate, "2026-09-11") {
		t.Fatal("无文件应判 false")
	}
}
