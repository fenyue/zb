// obsreport_test.go：假 fixture 表驱动（临时 sqlite 造 part/tool_usage 两表
// +临时 hits jsonl，零真实环境依赖）。覆盖：正常 / 锚点前后窗口边界 /
// hits 缺失 / hits 空文件 / 空 prompt 行 / JSON 字段名冻结守卫。
package obsreport

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

var testZone = time.FixedZone("CST", 8*3600)
var testAnchor = time.Date(2026, 11, 3, 19, 47, 0, 0, testZone)

const nbReadMsg = "File has not been read yet. Read the file first"

// partRow/toolRow fixture 行（时间经 UnixMilli 落库，与生产查询同式）。
type partRow struct {
	at   time.Time
	data string
}

type toolRow struct {
	at     time.Time
	errMsg string
}

// fixtureDB 建假 ZCode db：只含本包查询触碰的两表+时间索引（列集对齐
// analyze.go mustCols 实测列）。DSN 用 file:+ToSlash（analyze_test 同式，
// 避免盘符冒号被 DSN 解析歧义）。
func fixtureDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	defer db.Close()
	for _, s := range []string{
		`CREATE TABLE part (session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE tool_usage (session_id TEXT, tool_call_id TEXT, tool_name TEXT, status TEXT, error_type TEXT, error_message TEXT, started_at INTEGER)`,
		`CREATE INDEX idx_fixture_part_tc ON part(time_created)`,
		`CREATE INDEX idx_fixture_tool_started ON tool_usage(started_at)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	return dbPath
}

func seedFixture(t *testing.T, dbPath string, parts []partRow, tools []toolRow) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	defer db.Close()
	for i, p := range parts {
		if _, err := db.Exec(`INSERT INTO part (session_id, time_created, data) VALUES (?,?,?)`,
			fmt.Sprintf("s%d", i), p.at.UnixMilli(), p.data); err != nil {
			t.Fatalf("seed part %d: %v", i, err)
		}
	}
	for i, r := range tools {
		if _, err := db.Exec(`INSERT INTO tool_usage (session_id, tool_call_id, tool_name, status, error_type, error_message, started_at) VALUES (?,?,?,?,?,?,?)`,
			fmt.Sprintf("s%d", i), fmt.Sprintf("c%d", i), "Read", "error", "", r.errMsg, r.at.UnixMilli()); err != nil {
			t.Fatalf("seed tool_usage %d: %v", i, err)
		}
	}
}

// agentData 造 part.data JSON（口径路径 $.state.input.prompt）。
func agentData(tool, prompt string) string {
	return fmt.Sprintf(`{"tool":%q,"state":{"input":{"prompt":%q}}}`, tool, prompt)
}

func writeHits(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "guard-hits.jsonl")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write hits: %v", err)
	}
	return p
}

func floatNear(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("rate=nil, want %v", want)
	}
	if d := *got - want; d < -1e-9 || d > 1e-9 {
		t.Fatalf("rate=%v, want %v", *got, want)
	}
}

// TestObsReportRun 表驱动主用例。③④分母（checked）口径（2026-11-04 验收修正）：
// R-dispatch=锚后 Agent 非空 prompt、R-plan=Write file_path 含 task 路径段
// （双分隔符）、R-diff=Bash command 含 git commit、R-reviewer-mag=reviewer 派发。
func TestObsReportRun(t *testing.T) {
	beforeFrom := testAnchor.Add(-AnchorBeforeWindow)
	afterTo := testAnchor.Add(AnchorBeforeWindow)

	hitsData := strings.Join([]string{
		`{"ts":"2026-11-03T20:00:00+08:00","rule":"R-dispatch","action":"deny"}`,
		`{"ts":"2026-11-03T20:01:00+08:00","rule":"R-dispatch","action":"deny"}`,
		`{"ts":"2026-11-03T20:02:00+08:00","rule":"R-diff","action":"deny"}`,
		`{"ts":"2026-11-03T20:03:00+08:00","rule":"R-diff","action":"allow"}`, // allow 不作分子（壳侧 allow 不落盘）
		`{"ts":"2026-11-03T20:04:00+08:00","rule":"R-plan","action":"deny"}`,
		`{"ts":"2026-11-03T20:05:00+08:00","rule":"R-plan","action":"ask"}`, // ask 不作分子
		`{"ts":"2026-11-03T20:06:00+08:00","rule":"H-008","action":"deny"}`, // 非 R-* 四条：忽略
		"not-json-line", // 破损行：跳过+警告
		"",              // 尾空行：静默
	}, "\n")

	// 双分隔符 task 路径（R-plan checked 各计 1）；git commit Bash 行；
	// reviewer 派发行（R-reviewer-mag checked=1，同时进①分母）。
	taskWriteBack := `{"tool":"Write","state":{"input":{"file_path":"F:\\code\\proj\\task\\2026-11-04-obs-report.md"}}}`
	taskWriteFwd := `{"tool":"Write","state":{"input":{"file_path":"F:/code/proj/task/2026-11-04-obs-report.md"}}}`
	commitBash := `{"tool":"Bash","state":{"input":{"command":"git commit -m 'x'"}}}`
	reviewerAgent := `{"tool":"Agent","state":{"input":{"prompt":"review the diff","subagent_type":"reviewer"}}}`

	cases := []struct {
		name     string
		parts    []partRow
		tools    []toolRow
		hitsMode string // ""=不传路径 / "missing"=不存在 / "empty"=空文件 / "data"=hitsData
		setInj   bool
		inject   int64
		check    func(t *testing.T, rep *Report, warns []string)
	}{
		{
			name: "正常",
			parts: []partRow{
				// 锚前窗（指标①）：2 Agent 非空 prompt，1 含 Read
				{at: testAnchor.Add(-time.Hour), data: agentData("Agent", "use the Read tool first")},
				{at: testAnchor.Add(-2 * time.Hour), data: agentData("Agent", "just do it")},
				{at: testAnchor.Add(-3 * time.Hour), data: agentData("Bash", "Read files")}, // 非 Agent：SQL 粗筛即排除
				// LIKE 过匹配（含 "Agent" 字样）但 tool≠Agent：Go 侧精确判定排除
				{at: testAnchor.Add(-4 * time.Hour), data: `{"note":"Agent","tool":"Bash","state":{"input":{"prompt":"Read it"}}}`},
				// 锚后窗（指标①分子含小写 read=验收修正；同窗产出③④ checked）
				{at: testAnchor.Add(time.Hour), data: agentData("Agent", "Read it now")},
				{at: testAnchor.Add(2 * time.Hour), data: agentData("Agent", "no keyword here")},
				{at: testAnchor.Add(3 * time.Hour), data: agentData("Agent", "use the read tool first")}, // 小写 read 计入分子
				{at: testAnchor.Add(4 * time.Hour), data: reviewerAgent},                                 // reviewer 派发
				{at: testAnchor.Add(5 * time.Hour), data: agentData("Agent", "Read the plan first")},
				{at: testAnchor.Add(6 * time.Hour), data: taskWriteBack}, // R-plan checked（反斜杠）
				{at: testAnchor.Add(7 * time.Hour), data: taskWriteFwd},  // R-plan checked（正斜杠）
				{at: testAnchor.Add(8 * time.Hour), data: commitBash},    // R-diff checked ×2
				{at: testAnchor.Add(9 * time.Hour), data: commitBash},
				{at: beforeFrom.Add(-time.Hour), data: agentData("Agent", "Read older than window")}, // 锚前窗外
			},
			tools: []toolRow{
				{at: testAnchor.Add(-time.Hour), errMsg: nbReadMsg},
				{at: testAnchor.Add(-2 * time.Hour), errMsg: nbReadMsg},
				{at: testAnchor.Add(-3 * time.Hour), errMsg: nbReadMsg},
				{at: testAnchor.Add(-30 * time.Minute), errMsg: "permission denied"}, // 非目标错误不计
				{at: beforeFrom.Add(-time.Hour), errMsg: nbReadMsg},                  // 锚前窗外
				{at: testAnchor.Add(time.Hour), errMsg: nbReadMsg},
				{at: testAnchor.Add(2 * time.Hour), errMsg: nbReadMsg},
				{at: afterTo.Add(time.Hour), errMsg: nbReadMsg}, // 锚后窗外
			},
			hitsMode: "data",
			setInj:   true,
			inject:   53600,
			check: func(t *testing.T, rep *Report, warns []string) {
				floatNear(t, rep.ReadRateBefore, 0.5) // 1/2
				floatNear(t, rep.ReadRateAfter, 0.6)  // 3/5（Read/read 都计；reviewer 行不含 read）
				if rep.NotBeenReadBefore != 3 || rep.NotBeenReadAfter != 2 || rep.NotBeenReadDelta != -1 {
					t.Fatalf("notbeenread=%d/%d/%d, want 3/2/-1",
						rep.NotBeenReadBefore, rep.NotBeenReadAfter, rep.NotBeenReadDelta)
				}
				if rep.DenyRates == nil {
					t.Fatal("deny_rates=nil, want map")
				}
				floatNear(t, rep.DenyRates["R-dispatch"], 0.4)     // 2 deny / 5 Agent 非空 prompt
				floatNear(t, rep.DenyRates["R-plan"], 0.5)         // 1 deny / 2 Write task 行（双分隔符）
				floatNear(t, rep.DenyRates["R-diff"], 0.5)         // 1 deny / 2 git commit 行
				floatNear(t, rep.DenyRates["R-reviewer-mag"], 0.0) // 0 deny / 1 reviewer 派发（checked>0 → 0 非 null）
				floatNear(t, rep.DiffDeviationRate, 0.5)
				if rep.InjectBytes == nil || *rep.InjectBytes != 53600 {
					t.Fatalf("inject=%v, want 53600", rep.InjectBytes)
				}
				if len(warns) != 1 {
					t.Fatalf("warns=%v, want 1（破损行警告）", warns)
				}
			},
		},
		{
			// 窗口边界语义：>= 下界含、< 锚归锚前窗；① 锚后窗无上界（锚后
			// 边界行也计），② 锚后窗上界 [锚,锚+7d) 排除边界行。
			name: "锚点前后窗口边界",
			parts: []partRow{
				{at: beforeFrom, data: agentData("Agent", "Read at before boundary")},
				{at: beforeFrom.Add(-time.Millisecond), data: agentData("Agent", "Read out early")},
				{at: testAnchor.Add(-time.Millisecond), data: agentData("Agent", "Read pre anchor")},
				{at: testAnchor, data: agentData("Agent", "Read at anchor")},
				{at: afterTo, data: agentData("Agent", "Read at after boundary")},
			},
			tools: []toolRow{
				{at: beforeFrom, errMsg: nbReadMsg},
				{at: beforeFrom.Add(-time.Millisecond), errMsg: nbReadMsg},
				{at: testAnchor, errMsg: nbReadMsg},
				{at: afterTo.Add(-time.Millisecond), errMsg: nbReadMsg},
				{at: afterTo, errMsg: nbReadMsg},
			},
			hitsMode: "",
			check: func(t *testing.T, rep *Report, warns []string) {
				floatNear(t, rep.ReadRateBefore, 1.0)
				floatNear(t, rep.ReadRateAfter, 1.0)
				if rep.NotBeenReadBefore != 1 || rep.NotBeenReadAfter != 2 || rep.NotBeenReadDelta != 1 {
					t.Fatalf("notbeenread=%d/%d/%d, want 1/2/1",
						rep.NotBeenReadBefore, rep.NotBeenReadAfter, rep.NotBeenReadDelta)
				}
				if rep.DenyRates != nil || rep.DiffDeviationRate != nil {
					t.Fatal("hits 路径未传：③④应为 null")
				}
			},
		},
		{
			name:     "hits 缺失",
			parts:    []partRow{{at: testAnchor.Add(time.Hour), data: agentData("Agent", "Read ok")}},
			hitsMode: "missing",
			check: func(t *testing.T, rep *Report, warns []string) {
				if rep.DenyRates != nil || rep.DiffDeviationRate != nil {
					t.Fatal("hits 缺失：③④应为 null")
				}
				if len(warns) == 0 {
					t.Fatal("want fail-open 警告")
				}
				if rep.InjectBytes != nil {
					t.Fatal("inject 未提供应为 nil")
				}
			},
		},
		{
			name:     "hits 空文件",
			parts:    nil,
			hitsMode: "empty",
			check: func(t *testing.T, rep *Report, warns []string) {
				if rep.DenyRates != nil || rep.DiffDeviationRate != nil {
					t.Fatal("hits 空文件：③④应为 null")
				}
				if len(warns) == 0 {
					t.Fatal("want fail-open 警告")
				}
				if rep.ReadRateBefore != nil {
					t.Fatalf("空库锚前分母 0 率应为 nil, got %v", *rep.ReadRateBefore)
				}
			},
		},
		{
			// 空 prompt 行（含无 state.input 形态）不进分母——口径冻结。
			name: "空 prompt 行",
			parts: []partRow{
				{at: testAnchor.Add(time.Hour), data: agentData("Agent", "")},
				{at: testAnchor.Add(2 * time.Hour), data: `{"tool":"Agent"}`},
				{at: testAnchor.Add(3 * time.Hour), data: agentData("Agent", "Read it")},
			},
			hitsMode: "",
			check: func(t *testing.T, rep *Report, warns []string) {
				if rep.ReadRateBefore != nil {
					t.Fatalf("锚前分母 0 率应为 nil, got %v", *rep.ReadRateBefore)
				}
				floatNear(t, rep.ReadRateAfter, 1.0)
				if rep.NotBeenReadBefore != 0 || rep.NotBeenReadAfter != 0 || rep.NotBeenReadDelta != 0 {
					t.Fatal("空 tool_usage 应计 0")
				}
			},
		},
		{
			// checked=0 → 率 null（即使 hits 有 deny 计数）；R-diff 有分母照常出率。
			name: "checked 为零置 null",
			parts: []partRow{
				{at: testAnchor.Add(time.Hour), data: commitBash},
				{at: testAnchor.Add(2 * time.Hour), data: commitBash},
			},
			hitsMode: "data",
			check: func(t *testing.T, rep *Report, warns []string) {
				if rep.DenyRates == nil {
					t.Fatal("deny_rates=nil, want map")
				}
				for _, rule := range []string{"R-dispatch", "R-plan", "R-reviewer-mag"} {
					if rep.DenyRates[rule] != nil {
						t.Fatalf("%s=%v, want null（checked=0）", rule, *rep.DenyRates[rule])
					}
				}
				floatNear(t, rep.DenyRates["R-diff"], 0.5) // 1 deny / 2 commit
				floatNear(t, rep.DiffDeviationRate, 0.5)
				if rep.ReadRateAfter != nil {
					t.Fatalf("锚后无 Agent 行率应 null, got %v", *rep.ReadRateAfter)
				}
				if rep.ReadRateBefore != nil {
					t.Fatalf("锚前无 Agent 行率应 null, got %v", *rep.ReadRateBefore)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := fixtureDB(t)
			seedFixture(t, dbPath, tc.parts, tc.tools)
			opts := Options{ZcodeDB: dbPath, Anchor: testAnchor}
			switch tc.hitsMode {
			case "":
			case "missing":
				opts.HitsPath = filepath.Join(t.TempDir(), "no-such-guard-hits.jsonl")
			case "empty":
				opts.HitsPath = writeHits(t, "")
			case "data":
				opts.HitsPath = writeHits(t, hitsData)
			}
			if tc.setInj {
				v := tc.inject
				opts.InjectBytes = &v
			}
			rep, warns, err := Run(opts)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			tc.check(t, rep, warns)
		})
	}
}

// TestObsReportJSONFieldNames 字段名冻结守卫：JSON 字段集漂移=两期 diff 破坏。
func TestObsReportJSONFieldNames(t *testing.T) {
	b, err := json.Marshal(Report{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	want := []string{
		"deny_rates", "diff_deviation_rate", "inject_bytes",
		"notbeenread_after", "notbeenread_before", "notbeenread_delta",
		"read_rate_after", "read_rate_before",
		// 2026-11-04 二次验收新增：分组口径（scout/vision 混入分母致率永不
		// 达 100%，主判定改取写操作类聚合）+ 触发集合口径（复用
		// guard.ReadClauseApplies，与拦截器同源）。新增字段不改既有语义。
		"read_rate_by_agent", "read_rate_write_agents_after",
		"read_clause_compliance_after", "read_clause_triggered_after",
		// 2026-11-13 新增：探针命中计数（probe=true 行排除出③④分子后单列）。
		"probe_hits",
	}
	// 上面按字母序写；sort.Strings 后 read_clause_* 排在 read_rate_* 之前。
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON 字段集漂移: got %v want %v", got, want)
	}
}

// TestObsReportDBFailFast db 打不开（不存在路径）fail-fast 返回 error。
func TestObsReportDBFailFast(t *testing.T) {
	_, _, err := Run(Options{
		ZcodeDB: filepath.Join(t.TempDir(), "no-such-dir", "db.sqlite"),
		Anchor:  testAnchor,
	})
	if err == nil {
		t.Fatal("db 打开失败应 fail-fast 返回 error")
	}
}

// TestDenyCountsProbeFilter 探针过滤（2026-11-13）：probe=true 行不计分子、
// 单列计数；旧行（无 probe 字段）与显式 probe=false 行解析为 false 照常
// 计入——读取侧零迁移。
func TestDenyCountsProbeFilter(t *testing.T) {
	data := strings.Join([]string{
		`{"ts":"2026-11-03T20:00:00+08:00","rule":"R-write","action":"deny"}`,               // 旧行形态：无 probe 字段
		`{"ts":"2026-11-03T20:01:00+08:00","rule":"R-write","action":"deny","probe":true}`,  // 探针
		`{"ts":"2026-11-03T20:02:00+08:00","rule":"R-write","action":"deny","probe":true}`,  // 探针
		`{"ts":"2026-11-03T20:03:00+08:00","rule":"R-write","action":"deny","probe":false}`, // 显式 false=真实
		`{"ts":"2026-11-03T20:04:00+08:00","rule":"R-plan","action":"deny","probe":true}`,   // 探针行跨 rule 都排除
		`{"ts":"2026-11-03T20:05:00+08:00","rule":"R-write","action":"allow"}`,              // allow 不作分子
	}, "\n")
	counts, probeN, warns := denyCounts(writeHits(t, data))
	if len(warns) != 0 {
		t.Fatalf("warns=%v, want 空", warns)
	}
	if probeN != 3 {
		t.Fatalf("probeN=%d, want 3", probeN)
	}
	if counts["R-write"] != 2 || counts["R-plan"] != 0 {
		t.Fatalf("counts=%v, want R-write=2（1 旧行+1 显式 false）R-plan=0", counts)
	}
}

// TestObsReportProbeHitsRun 端到端：混合 jsonl 经 Run 后③④分子只含非探针
// deny，报告单列探针计数（分列不吞数据）。
func TestObsReportProbeHitsRun(t *testing.T) {
	dbPath := fixtureDB(t)
	// checked：R-dispatch=1（锚后 1 个 Agent 非空 prompt）
	seedFixture(t, dbPath, []partRow{
		{at: testAnchor.Add(time.Hour), data: agentData("Agent", "Read it")},
	}, nil)
	hits := strings.Join([]string{
		`{"ts":"2026-11-03T20:00:00+08:00","rule":"R-dispatch","action":"deny"}`,
		`{"ts":"2026-11-03T20:01:00+08:00","rule":"R-dispatch","action":"deny","probe":true}`,
		`{"ts":"2026-11-03T20:02:00+08:00","rule":"R-write","action":"deny","probe":true}`,
	}, "\n")
	rep, warns, err := Run(Options{ZcodeDB: dbPath, Anchor: testAnchor, HitsPath: writeHits(t, hits)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(warns) != 0 {
		t.Fatalf("warns=%v, want 空", warns)
	}
	floatNear(t, rep.DenyRates["R-dispatch"], 1.0) // 1 真实 deny / 1 checked；未过滤应为 2.0
	if rep.ProbeHits != 2 {
		t.Fatalf("ProbeHits=%d, want 2", rep.ProbeHits)
	}
}
