package analyze

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// fixture 时间锚点：全部取本地时区 2026-09-09 白天，窗口 = [09-09, 09-10)。
// 幻影行 u2：input=1M、cache_read=999000（non_cache=1000 ≤2K，pure），
// 紧邻 u1=10K/u3=20K，1M > 2.2×两者 → 知识库判别式命中。
// fxBig：连续大上下文会话（3 请求 input=90 万、non_cache=1000）——水位
// 超纪律且逼近硬限，但相邻同量级 → 非幻影（重算口径的正面样本）。
// fxTool：错误双源会话（tool_usage 主源 + part 补充 + callID 去重）。
var (
	fxA     = time.Date(2026, 9, 9, 10, 0, 0, 0, time.Local)
	fxB     = time.Date(2026, 9, 9, 11, 0, 0, 0, time.Local)
	fxC     = time.Date(2026, 9, 9, 12, 0, 0, 0, time.Local)
	fxD     = time.Date(2026, 9, 9, 14, 0, 0, 0, time.Local)
	fxR0    = time.Date(2026, 9, 9, 13, 0, 0, 0, time.Local)
	fxPart  = time.Date(2026, 9, 9, 15, 0, 0, 0, time.Local)
	fxBig1  = time.Date(2026, 9, 9, 16, 0, 0, 0, time.Local)
	fxToolT = time.Date(2026, 9, 9, 17, 0, 0, 0, time.Local)
	fxOut   = time.Date(2026, 9, 8, 23, 0, 0, 0, time.Local) // 窗口外
)

const (
	fxMain1  = "sess_main_1"
	fxSub1   = "sess_subagent_agent_x1"
	fxRetry  = "sess_main_retry"
	fxBig    = "sess_main_big"
	fxTool   = "sess_main_tool"
	fxModel  = "GLM-5.3"
	fxModel2 = "GLM-5.3-Flash"
	toolErrJ = `{"type":"tool","callID":"c1","tool":"Edit","state":{"status":"error","error":"File has not been read yet","input":{}}}`
	// pt_dup 与 tool_usage 行同 callID（call_dup_1）→ 补充源去重，不计数。
	ptDupJ = `{"type":"tool","callID":"call_dup_1","tool":"Edit","state":{"status":"error","error":"String to replace not found in file. String: \"zzz\"","input":{"file_path":"F:/code/dup.go"}}}`
	// pt_supp：tool_usage 未覆盖 → 计入补充源；input 带 file_path（target 提取）。
	ptSuppJ = `{"type":"tool","callID":"call_supp_1","tool":"Read","state":{"status":"error","error":"File has not been read yet. (F:/x.go)","input":{"file_path":"F:/code/x.go"}}}`
)

type muInsert struct {
	id, rid             string
	attempt             int64
	sid                 string
	model               string
	ts                  time.Time
	in, out, cr, cw, rn int64
	turn, status        string
	qs                  string // query_source 软信号列（compact 等；缺省 ""）
}

// buildFixture 在 dir 下建 mini db.sqlite（测试自有库，允许写入）。
// dropCacheCol=true 时 model_usage 缺 cache_read_input_tokens 列（fail-closed 用例）。
func buildFixture(t *testing.T, dir string, dropCacheCol bool) string {
	t.Helper()
	path := filepath.Join(dir, "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	muCols := `id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT,
		query_source TEXT`
	if !dropCacheCol {
		muCols += `, cache_read_input_tokens INTEGER`
	}
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表 %q: %v", q, err)
		}
	}
	exec(`CREATE TABLE model_usage(` + muCols + `)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)

	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	addMU := func(m muInsert) {
		q := `INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message,query_source`
		args := []any{m.id, m.rid, m.attempt, m.sid, m.model, m.ts.UnixMilli(), m.in, m.out, m.cw, m.rn, m.turn, m.status, nil, nil, m.qs}
		if !dropCacheCol {
			q += `,cache_read_input_tokens`
			args = append(args, m.cr)
		}
		q += `) VALUES(` + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + `)`
		must(q, args...)
	}
	mk := func(id, rid, sid, model string, ts time.Time, in, out, cr, cw, rn int64, turn, status string) muInsert {
		return muInsert{id: id, rid: rid, sid: sid, model: model, ts: ts,
			in: in, out: out, cr: cr, cw: cw, rn: rn, turn: turn, status: status}
	}
	// 主会话：普通 A / 幻影 B / 普通 C，另有窗口外 E（必须被排除）。
	addMU(mk("u1", "req_a", fxMain1, fxModel, fxA, 10000, 1000, 5000, 2000, 3000, "ta", "completed"))
	addMU(mk("u2", "req_b", fxMain1, fxModel, fxB, 1000000, 500, 999000, 0, 0, "tb", "completed"))
	addMU(mk("u3", "req_c", fxMain1, fxModel, fxC, 20000, 2000, 8000, 1000, 0, "tc", "completed"))
	addMU(mk("u4", "req_e", fxMain1, fxModel, fxOut, 999999, 999, 0, 0, 0, "tz", "completed"))
	// 子代理：单请求 250K（<300K 水位线）→ v2 口径无超限异常（旧累计口径已废弃）。
	addMU(mk("u5", "req_d", fxSub1, fxModel, fxD, 250000, 20000, 100000, 5000, 7000, "ts", "completed"))
	// 大上下文会话：3 请求 input=90 万（over_300k 与 over_900k 各 3），
	// non_cache=1000/请求，相邻同量级 → 非幻影。
	for i := 0; i < 3; i++ {
		addMU(mk(fmt.Sprintf("bg%d", i), fmt.Sprintf("req_bg%d", i), fxBig, fxModel2,
			fxBig1.Add(time.Duration(i)*time.Minute), 900000, 500, 899000, 1000, 2000,
			fmt.Sprintf("g%d", i), "completed"))
	}
	// 高重试：7 个 logical_request_id 各 attempt_index=2 → high_retry(7)；
	// ur3 status=rate_limited → error_requests=1。
	for i := 0; i < 7; i++ {
		st := "completed"
		if i == 3 {
			st = "rate_limited"
		}
		addMU(muInsert{id: fmt.Sprintf("ur%d", i), rid: fmt.Sprintf("req_r%d", i), attempt: 2,
			sid: fxRetry, model: fxModel, ts: fxR0.Add(time.Duration(i) * time.Minute),
			in: 1000, out: 100, status: st})
	}
	addSess := func(id, title string, ts time.Time) {
		must(`INSERT INTO session(id,title,path,time_created) VALUES(?,?,?,?)`, id, title, "C:/w", ts.UnixMilli())
	}
	addSess(fxMain1, "主会话一", fxA)
	addSess(fxSub1, "子代理甲", fxD)
	addSess(fxRetry, "重试会话", fxR0)
	addSess(fxBig, "大上下文会话", fxBig1)
	addSess(fxTool, "错误双源会话", fxToolT)

	// part：窗口内 2 条 tool error（callID c1 不在 tool_usage → 计入）+ 窗口外
	// 1 条（排除）+ 非 tool 的 status:error（排除）+ 正常 tool（不计数）。
	addPart := func(id, sid string, ts time.Time, data string, seq int) {
		must(`INSERT INTO part(id,message_id,session_id,time_created,data,sequence) VALUES(?,?,?,?,?,?)`,
			id, "m_"+id, sid, ts.UnixMilli(), data, seq)
	}
	addPart("p1", fxMain1, fxPart, toolErrJ, 1)
	addPart("p2", fxMain1, fxPart.Add(time.Minute), toolErrJ, 2)
	addPart("p3", fxMain1, fxOut, toolErrJ, 3)
	addPart("p4", fxMain1, fxPart, `{"type":"timeline","state":{"status":"error"}}`, 4)
	addPart("p5", fxMain1, fxPart, `{"type":"tool","state":{"status":"completed","output":"ok"}}`, 5)
	// fxTool：pt_dup（同 callID，去重）+ pt_supp（补充源计入）。
	addPart("pd", fxTool, fxToolT, ptDupJ, 6)
	addPart("ps", fxTool, fxToolT.Add(time.Minute), ptSuppJ, 7)
	// tool_usage 主源：call_dup_1（String: 截断归一样本）。
	must(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
		VALUES(?,?,?,?,?,?,?)`,
		"tu1", fxTool, "call_dup_1", "Edit", "error", fxToolT.UnixMilli(),
		`String to replace not found in file. String: "abc different each time"`)
	return path
}

func fxOpts(fdb, dataDir string) Options {
	return Options{
		Since:   time.Date(2026, 9, 9, 0, 0, 0, 0, time.Local),
		Until:   time.Date(2026, 9, 10, 0, 0, 0, 0, time.Local),
		ZCodeDB: fdb, DataDir: dataDir,
	}
}

// bigAnomsJ 是 fxBig 的期望异常 JSON（params 键序=encoding/json 字典序）。
func bigAnomsJ() string {
	p := fmt.Sprintf(`"params":{"non_cache_total":3000,"over_300k_requests":3,"over_900k_requests":3,"peak_input":900000,"peak_time":%d}`,
		fxBig1.UnixMilli())
	return fmt.Sprintf(`[{"type":"ctx_over_discipline","count":3,%s},{"type":"ctx_near_hardlimit","count":3,%s}]`, p, p)
}

// TestRunSkipCluster（P5）：SkipCluster=true 跳过聚类（Result.Cluster=nil，
// candidate 零写入）但三表 upsert 照常（增量模式幂等重刷）；false 对照
// 仍产出 ClusterStat（即使零候选，统计结构非 nil）。
func TestRunSkipCluster(t *testing.T) {
	run := func(skip bool) (*Result, string) {
		tmp := t.TempDir()
		fdb := buildFixture(t, tmp, false)
		dataDir := filepath.Join(tmp, "data")
		opts := fxOpts(fdb, dataDir)
		opts.SkipCluster = skip
		res, err := Run(opts)
		if err != nil {
			t.Fatalf("Run(skip=%v): %v", skip, err)
		}
		return res, dataDir
	}

	resSkip, dataDir := run(true)
	if resSkip.Cluster != nil {
		t.Errorf("SkipCluster=true 应无 ClusterStat: %+v", resSkip.Cluster)
	}
	// 三表照常写：usage_snapshot 非空即证明（fixture 4 行）。
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	snaps, err := st.ReadUsageSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 4 {
		t.Errorf("SkipCluster 不应影响三表写入：snapshot 行数=%d want 4", len(snaps))
	}

	resFull, _ := run(false)
	if resFull.Cluster == nil {
		t.Error("SkipCluster=false 应产出 ClusterStat（对照）")
	}
}

func TestRunFixture(t *testing.T) {
	tmp := t.TempDir()
	fdb := buildFixture(t, tmp, false)
	dataDir := filepath.Join(tmp, "data")

	res, err := Run(fxOpts(fdb, dataDir))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Window != "2026-09-09~2026-09-09" {
		t.Errorf("window=%q", res.Window)
	}
	// 5 会话中 top5 只统计有 usage 行的 4 个（fxTool 仅错误行，无 usage）。
	if res.SessionsTotal != 4 || res.SubagentSessions != 1 || res.MainSessions != 3 {
		t.Errorf("会话计数 %+v", res)
	}
	wantReal := TokensAgg{MainIn: 2737000, MainOut: 5200, SubIn: 250000, SubOut: 20000,
		CacheRead: 2810000, MainCacheWrite: 6000, SubCacheWrite: 5000,
		MainReasoning: 9000, SubReasoning: 7000}
	if res.Tokens != wantReal {
		t.Errorf("真实口径 tokens=%+v want %+v", res.Tokens, wantReal)
	}
	wantRaw := TokensAgg{MainIn: 3737000, MainOut: 5700, SubIn: 250000, SubOut: 20000,
		CacheRead: 3809000, MainCacheWrite: 6000, SubCacheWrite: 5000,
		MainReasoning: 9000, SubReasoning: 7000}
	if res.TokensRaw != wantRaw {
		t.Errorf("含幻影口径 tokens_raw=%+v want %+v", res.TokensRaw, wantRaw)
	}
	if res.Phantom != (PhantomStat{Requests: 1, Sessions: 1, Pure: 1, Partial: 0}) {
		t.Errorf("phantom=%+v", res.Phantom)
	}
	// 双源错误：p1+p2（part 计入）+ tu1（tool_usage 计入）+ ps（part 补充计入）
	// = 4；pd 与 tu1 同 callID 被去重（若去重失效=5）。
	if res.ToolErrorsTotal != 4 {
		t.Errorf("tool_errors_total=%d want 4（callID 去重后）", res.ToolErrorsTotal)
	}

	// models：In 降序，fxModel2（big 单会话）> fxModel（3 会话）。
	if len(res.Models) != 2 {
		t.Fatalf("models len=%d: %+v", len(res.Models), res.Models)
	}
	if res.Models[0] != (ModelAgg{Model: fxModel2, In: 2700000, Out: 1500,
		CacheRead: 2697000, CacheWrite: 3000, Sessions: 1}) {
		t.Errorf("models[0]=%+v", res.Models[0])
	}
	if res.Models[1] != (ModelAgg{Model: fxModel, In: 287000, Out: 23700,
		CacheRead: 113000, CacheWrite: 8000, Sessions: 3}) {
		t.Errorf("models[1]=%+v", res.Models[1])
	}

	// top5：tokens 降序 big > x1 > main_1 > retry；新口径字段逐一核。
	if len(res.Top5Sessions) != 4 {
		t.Fatalf("top5 len=%d: %+v", len(res.Top5Sessions), res.Top5Sessions)
	}
	checkBrief := func(i int, sid, title string, tok int64, anomalies string) *SessionBrief {
		t.Helper()
		b := res.Top5Sessions[i]
		if b.SessionID != sid || b.Title != title || b.Tokens != tok {
			t.Errorf("top%d = %+v want %s/%s/%d", i+1, b, sid, title, tok)
		}
		got, _ := json.Marshal(b.Anomalies)
		if string(got) != anomalies {
			t.Errorf("top%d anomalies=%s want %s", i+1, got, anomalies)
		}
		return &res.Top5Sessions[i]
	}
	big := checkBrief(0, fxBig, "大上下文会话", 2701500, bigAnomsJ())
	if big.AgentKind != "main" || big.Model != fxModel2 ||
		big.PeakInput != 900000 || big.PeakTime != fxBig1.UnixMilli() ||
		big.NonCacheTotal != 3000 || big.CacheWriteTotal != 3000 || big.ReasoningTotal != 6000 ||
		big.Requests != 3 || big.Turns != 3 || big.Over300K != 3 || big.Over900K != 3 ||
		big.ErrorRequests != 0 {
		t.Errorf("big 水位字段=%+v", big)
	}
	sub := checkBrief(1, fxSub1, "子代理甲", 270000, `[]`)
	if sub.Model != fxModel || sub.PeakInput != 250000 || sub.PeakTime != fxD.UnixMilli() ||
		sub.NonCacheTotal != 150000 || sub.Requests != 1 || sub.Turns != 1 ||
		sub.Over300K != 0 || sub.Over900K != 0 || sub.ErrorRequests != 0 {
		t.Errorf("sub 水位字段=%+v", sub)
	}
	main1 := checkBrief(2, fxMain1, "主会话一", 33000, `[{"type":"tool_errors","count":2}]`)
	// 幻影行 u2（1M）不进 peak/over/nonCache；但 requests/turns 含它。
	if main1.PeakInput != 20000 || main1.PeakTime != fxC.UnixMilli() ||
		main1.NonCacheTotal != 17000 || main1.Requests != 3 || main1.Turns != 3 ||
		main1.Over300K != 0 || main1.Over900K != 0 {
		t.Errorf("main1 水位字段=%+v", main1)
	}
	retry := checkBrief(3, fxRetry, "重试会话", 7700, `[{"type":"high_retry","count":7}]`)
	if retry.Requests != 7 || retry.Turns != 0 || retry.ErrorRequests != 1 ||
		retry.PeakInput != 1000 || retry.NonCacheTotal != 7000 {
		t.Errorf("retry 水位字段=%+v", retry)
	}

	// usage_snapshot：4 行精确值（幻影行剔除出 token 列、phantom=1 记数）。
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	snaps, err := st.ReadUsageSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	wantSnap := map[string]store.UsageRow{
		"2026-09-09|" + fxMain1 + "|" + fxModel: {Date: "2026-09-09", SessionID: fxMain1,
			AgentKind: "main", Model: fxModel, TokIn: 30000, TokOut: 3000, CacheRead: 13000,
			CacheWrite: 3000, Reasoning: 3000, Phantom: 1},
		"2026-09-09|" + fxSub1 + "|" + fxModel: {Date: "2026-09-09", SessionID: fxSub1,
			AgentKind: "subagent", Model: fxModel, TokIn: 250000, TokOut: 20000, CacheRead: 100000,
			CacheWrite: 5000, Reasoning: 7000},
		"2026-09-09|" + fxRetry + "|" + fxModel: {Date: "2026-09-09", SessionID: fxRetry,
			AgentKind: "main", Model: fxModel, TokIn: 7000, TokOut: 700},
		"2026-09-09|" + fxBig + "|" + fxModel2: {Date: "2026-09-09", SessionID: fxBig,
			AgentKind: "main", Model: fxModel2, TokIn: 2700000, TokOut: 1500, CacheRead: 2697000,
			CacheWrite: 3000, Reasoning: 6000},
	}
	if len(snaps) != len(wantSnap) {
		t.Fatalf("usage_snapshot 行数=%d want %d: %+v", len(snaps), len(wantSnap), snaps)
	}
	for _, s := range snaps {
		k := s.Date + "|" + s.SessionID + "|" + s.Model
		w, ok := wantSnap[k]
		if !ok {
			t.Fatalf("多余 snapshot 行 %+v", s)
		}
		if s != w {
			t.Errorf("snapshot %s = %+v want %+v", k, s, w)
		}
	}

	// daily_report：单日窗口，摘要与窗口级 Result 同值。
	var daily Result
	if err := readDailyReport(t, dataDir, "2026-09-09", &daily); err != nil {
		t.Fatal(err)
	}
	if daily.Window != res.Window || daily.Tokens != wantReal || daily.TokensRaw != wantRaw ||
		daily.Phantom != res.Phantom || daily.SessionsTotal != 4 || daily.ToolErrorsTotal != 4 ||
		len(daily.Models) != 2 || len(daily.Top5Sessions) != 4 {
		t.Errorf("daily_report 摘要漂移: %+v", daily)
	}

	// session_cache：窗口级体检（fxTool 仅错误行也在内，tokens=0）。
	cache := readSessionCache(t, dataDir)
	wantCache := map[string]string{
		fxMain1: `[{"type":"tool_errors","count":2}]`,
		fxSub1:  `[]`,
		fxRetry: `[{"type":"high_retry","count":7}]`,
		fxBig:   bigAnomsJ(),
		fxTool:  `[{"type":"tool_errors","count":2}]`,
	}
	if len(cache) != len(wantCache) {
		t.Fatalf("session_cache 行数=%d want %d", len(cache), len(wantCache))
	}
	for sid, aj := range wantCache {
		got, ok := cache[sid]
		if !ok || got.json != aj {
			t.Errorf("session_cache[%s]=%+v want anomalies %s", sid, got, aj)
		}
	}
	if cache[fxBig].tokens != 2701500 || cache[fxBig].date != "2026-09-09" {
		t.Errorf("session_cache[fxBig]=%+v", cache[fxBig])
	}

	// 幂等：同窗口重跑，三表全量内容一致。
	d1 := dumpAll(t, dataDir)
	res2, err := Run(fxOpts(fdb, dataDir))
	if err != nil {
		t.Fatalf("重跑 Run: %v", err)
	}
	if j1, j2 := mustJSON(t, res), mustJSON(t, res2); j1 != j2 {
		t.Errorf("重跑 Result 漂移:\n%s\nvs\n%s", j1, j2)
	}
	if d2 := dumpAll(t, dataDir); d2 != d1 {
		t.Errorf("幂等失败：重跑后库内容变化\n--- 第一次 ---\n%s\n--- 第二次 ---\n%s", d1, d2)
	}
}

// TestLoadToolErrorsDetail：双源归一细节——分类/截断归一/target/去重/raw_status。
func TestLoadToolErrorsDetail(t *testing.T) {
	tmp := t.TempDir()
	fdb := buildFixture(t, tmp, false)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(fdb)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	since := time.Date(2026, 9, 9, 0, 0, 0, 0, time.Local)
	until := time.Date(2026, 9, 10, 0, 0, 0, 0, time.Local)
	errs, err := loadToolErrors(db, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 4 {
		t.Fatalf("len=%d want 4: %+v", len(errs), errs)
	}
	// 依时间序：p1 < p2（fxPart）< tu1（fxToolT）< ps（fxToolT+1m）。
	byTool := map[string][]ToolError{}
	for _, e := range errs {
		byTool[e.Tool] = append(byTool[e.Tool], e)
	}
	if len(byTool["Edit"]) != 3 || len(byTool["Read"]) != 1 {
		t.Fatalf("按工具分布=%+v", byTool)
	}
	// tu1：tool_usage 主源，String: 截断归一，无 target。
	tu := byTool["Edit"][2] // 时间序第三条 Edit（p1,p2 为 part 的前两条）
	if tu.Category != "old-string-not-found" ||
		tu.Message != "String to replace not found in file." ||
		tu.Target != "" || tu.RawStatus != "error" || tu.Time != fxToolT.UnixMilli() {
		t.Errorf("tool_usage 源条目=%+v", tu)
	}
	// ps：part 补充源，target 从 state.input.file_path 提取。
	ps := byTool["Read"][0]
	if ps.Category != "not-read-yet" || ps.Target != "F:/code/x.go" ||
		ps.RawStatus != "error" || ps.Time != fxToolT.Add(time.Minute).UnixMilli() {
		t.Errorf("part 补充源条目=%+v", ps)
	}
	// pd（call_dup_1）被去重：不存在 Message 含 "zzz" 的条目。
	for _, e := range errs {
		if strings.Contains(e.Message, "zzz") || strings.Contains(e.Message, "abc") {
			t.Errorf("callID 去重失效: %+v", e)
		}
	}
}

// TestLoadToolErrorsCancelExcluded（T2）：取消类 error_type 整体剔除不进
// 聚合；seenCalls 全量填充（part 孪生取消行不泄漏）；part-only 取消行按
// 文案子串兜底；其他 error_type 行不受影响。
func TestLoadToolErrorsCancelExcluded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	createTrendTables(t, db) // trend_test.go 的建表 helper（同包共享）
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	addTU := func(id, callID, tool, errType, msg string, ts int64) {
		must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,status,
			started_at,exit_code,error_type,error_code,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, "sess_cancel", "tu_"+id, callID, tool, "error", ts, nil, errType, nil, msg)
	}
	addPart := func(id, callID, tool, errMsg string, ts int64) {
		j := fmt.Sprintf(`{"type":"tool","callID":%q,"tool":%q,"state":{"status":"error","error":%q,"input":{}}}`,
			callID, tool, errMsg)
		must(`INSERT INTO part(id,message_id,session_id,time_created,data,sequence) VALUES(?,?,?,?,?,?)`,
			id, "m_"+id, "sess_cancel", ts, j, 1)
	}
	// 主源取消行：两类 error_type × 多工具名（取证形态 Bash/TaskOutput/Agent）。
	addTU("c1", "cc1", "Bash", "tool_cancelled", "Bash was cancelled by user", 1000)
	addTU("c2", "cc2", "TaskOutput", "tool_cancelled", "Tool use was cancelled by user", 2000)
	addTU("c3", "cc3", "Bash", "stream_recovery_interrupted_tool", "Tool call interrupted during streaming recovery", 3000)
	// part 孪生取消行（callID 与主源取消行相同）：seenCalls 缺口即孪生泄漏。
	addPart("pc1", "cc1", "Bash", "Bash was cancelled by user", 1100)
	// part-only 取消行（无 tool_usage 孪生）：文本子串兜底跳过。
	addPart("pc2", "pc9", "Agent", "Agent was cancelled by user", 4000)
	addPart("pc3", "pc8", "Bash", "interrupted during streaming recovery", 5000)
	// 对照：非取消 error_type 与 NULL error_type 均正常进聚合。
	addTU("r1", "cr1", "Edit", "tool_execution_failed", `String to replace not found in file. String: "x"`, 6000)
	addTU("r2", "cr2", "Read", "", "File has not been read yet. Read it first.", 7000)

	errs, err := loadToolErrorsIn(db, nil, nil, "") // 全窗口（since/until=nil）
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 2 {
		t.Fatalf("len=%d want 2（仅非取消对照行）: %+v", len(errs), errs)
	}
	for _, e := range errs {
		if strings.Contains(e.Message, "cancel") || strings.Contains(e.Message, "interrupted") {
			t.Errorf("取消行泄漏进聚合: %+v", e)
		}
	}
	cats := map[string]int{}
	for _, e := range errs {
		cats[e.Category]++
	}
	if cats["old-string-not-found"] != 1 || cats["not-read-yet"] != 1 {
		t.Errorf("对照行分类计数=%+v", cats)
	}
}

// TestCategorizeError：十类分类表驱动（移植 export_report.py 顺序敏感口径）。
func TestCategorizeError(t *testing.T) {
	cases := []struct{ in, want string }{
		{"File has not been read yet. Read it first.", "not-read-yet"},
		{"File has been modified since read", "modified-since-read"},
		{"String to replace not found in file.", "old-string-not-found"},
		{"off-peak-ticket-expired", "off-peak-ticket"},
		{"quota 1310 exceeded", "quota-limit"},
		{"code: 1310.", "quota-limit"},      // 错误码独立（前后标点/边界）
		{"err 13100 out of range", "other"}, // 内嵌更长数字串不算命中（防误判）
		{"ts=11310 marker", "other"},
		{"rate_limited by provider", "quota-limit"},
		{"Agent was cancelled by user", "agent-cancelled"},
		{"Bash was cancelled", "bash-cancelled"},
		{"read ECONNRESET", "network-tls"},
		{"TLS handshake failed", "network-tls"},
		{"inputSchema validation error", "input-schema"},
		{"some unknown failure", "other"},
		{"", "other"},
	}
	for _, c := range cases {
		if got := categorizeError(c.in); got != c.want {
			t.Errorf("categorizeError(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

// TestNormalizeErrorText：String to replace not found 在 "String:" 处截断。
func TestNormalizeErrorText(t *testing.T) {
	in := "String to replace not found in file.\nString: \"old content differs\""
	if got := normalizeErrorText(in); got != "String to replace not found in file." {
		t.Errorf("normalizeErrorText=%q", got)
	}
	// 无 String: 段则原样（去首尾空白）。
	if got := normalizeErrorText("  plain error  "); got != "plain error" {
		t.Errorf("plain=%q", got)
	}
	// 非该族错误不受影响。
	if got := normalizeErrorText("other error String: x"); got != "other error String: x" {
		t.Errorf("other=%q", got)
	}
}

// TestToolErrorHealed：自愈判定正反例——错误行之后 healedWindowMs 内同
// (session_id,tool_name) 出现 completed=已自愈；不同工具/超窗/无后续/
// 完成行不晚于错误行=未自愈。
func TestToolErrorHealed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	exec(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER, input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
	tu := func(id, sid, tool, status string, ts int64) {
		if _, err := db.Exec(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
			VALUES(?,?,?,?,?,?,?)`, id, sid, "call_"+id, tool, status, ts, "boom"); err != nil {
			t.Fatalf("插入 %s: %v", id, err)
		}
	}
	var t0 int64 = 1_800_000_000_000
	tu("ea", "sa", "Edit", "error", t0)
	tu("ca", "sa", "Edit", "completed", t0+100_000) // 窗口内同工具 → ea 自愈
	tu("eb", "sb", "Edit", "error", t0)             // 无后续 completed
	tu("ec", "sc", "Edit", "error", t0)
	tu("cc", "sc", "Bash", "completed", t0+50_000) // 同会话不同工具 → 不算
	tu("ed", "sd", "Edit", "error", t0)
	tu("cd", "sd", "Edit", "completed", t0+healedWindowMs+1) // 超 300s 窗口
	tu("ee", "se", "Edit", "error", t0)
	tu("ce", "se", "Edit", "completed", t0) // 同刻（须严格晚于错误行）
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	fdb, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer fdb.Close()
	errs, _, err := toolUsageErrorsIn(fdb, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]bool{}
	for _, e := range errs {
		byID[e.SessionID] = e.Healed
	}
	for sid, want := range map[string]bool{"sa": true, "sb": false, "sc": false, "sd": false, "se": false} {
		healed, ok := byID[sid]
		if !ok {
			t.Fatalf("会话 %s 缺错误行: %+v", sid, errs)
		}
		if healed != want {
			t.Errorf("session %s healed=%v 期望 %v", sid, healed, want)
		}
	}
}

// TestSchemaFailClosed：缺列必须报"ZCode schema 变更"且不产出半截数据
// （fail-closed 时 dataDir 尚未创建——store 在 schema 校验通过后才打开）。
func TestSchemaFailClosed(t *testing.T) {
	tmp := t.TempDir()
	fdb := buildFixture(t, tmp, true) // model_usage 缺 cache_read_input_tokens
	dataDir := filepath.Join(tmp, "data")
	_, err := Run(fxOpts(fdb, dataDir))
	if err == nil || !strings.Contains(err.Error(), "ZCode schema 变更") {
		t.Fatalf("期望 fail-closed 报错，得到: %v", err)
	}
	if _, statErr := os.Stat(dataDir); !os.IsNotExist(statErr) {
		t.Errorf("fail-closed 后 dataDir 不应被创建/写入: stat err=%v", statErr)
	}
}

// mustJSON 序列化比对用（Result 含切片不可结构体直比）。
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readDailyReport(t *testing.T, dataDir, date string, out *Result) error {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "zkb-index.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	var js string
	err = db.QueryRow(`SELECT summary_json FROM daily_report WHERE date=?`, date).Scan(&js)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(js), out)
}

type cacheRow struct {
	date   string
	tokens int64
	json   string
}

func readSessionCache(t *testing.T, dataDir string) map[string]cacheRow {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "zkb-index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT session_id, date, tokens, anomalies_json FROM session_cache`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]cacheRow{}
	for rows.Next() {
		var sid string
		var r cacheRow
		if err := rows.Scan(&sid, &r.date, &r.tokens, &r.json); err != nil {
			t.Fatal(err)
		}
		out[sid] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// dumpAll 导出三表全行（排序稳定），幂等比对用。
func dumpAll(t *testing.T, dataDir string) string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "zkb-index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		`SELECT date,session_id,agent_kind,model,tok_in,tok_out,cache_read,cache_write,reasoning,phantom
			 FROM usage_snapshot ORDER BY date,session_id,model`,
		`SELECT date,summary_json FROM daily_report ORDER BY date`,
		`SELECT session_id,date,tokens,anomalies_json FROM session_cache ORDER BY session_id`,
	}
	var b strings.Builder
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for _, v := range vals {
				fmt.Fprintf(&b, "|%v", v)
			}
			b.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return b.String()
}

// TestCancelExcludePredicateMatchesMap 锁 Go map 与 SQL 谓词字面量双源一致：
// 取消类集合未来增删第三种类型时改一漏一即红（主源 map 剔除/SQL 出口不剔
// 或反之），同族教训=常量拼测试验常量（2026-09-20 reviewer 建议）。
func TestCancelExcludePredicateMatchesMap(t *testing.T) {
	i := strings.Index(cancelExcludePredicate, "IN (")
	if i < 0 {
		t.Fatalf("谓词缺少 IN 子句: %q", cancelExcludePredicate)
	}
	inner := cancelExcludePredicate[i+len("IN ("):]
	if j := strings.Index(inner, ")"); j >= 0 {
		inner = inner[:j]
	}
	got := map[string]bool{}
	for _, part := range strings.Split(inner, ",") {
		v := strings.Trim(strings.TrimSpace(part), "'")
		if v == "" {
			t.Fatalf("IN 列表存在空项: %q", cancelExcludePredicate)
		}
		got[v] = true
	}
	if len(got) != len(cancelledErrTypes) {
		t.Fatalf("谓词集合 %d 项 ≠ map 集合 %d 项: %v vs %v",
			len(got), len(cancelledErrTypes), got, cancelledErrTypes)
	}
	for k := range cancelledErrTypes {
		if !got[k] {
			t.Errorf("谓词缺少 map 中的取消类型 %q（双源失同步）", k)
		}
	}
}

// ---- 幻影口径 v3：compact 豁免 + 午夜哨兵（2026-10-21）----

// miniMU 建只含 model_usage（含 query_source 软信号列）的最小库，供幻影
// 口径绕过 verifySchema 直测 loadUsageIn/detectPhantoms/loadSentinels。
func miniMU(t *testing.T) (*sql.DB, func()) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "mu.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER,
		reasoning_tokens INTEGER, turn_id TEXT, status TEXT,
		error_type TEXT, error_message TEXT, query_source TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	return db, func() { db.Close() }
}

func mustMU(t *testing.T, db *sql.DB, id, sid string, ts time.Time, in, cr int64, qs string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,
		session_id,model_id,started_at,input_tokens,output_tokens,
		cache_read_input_tokens,cache_creation_input_tokens,reasoning_tokens,
		turn_id,status,error_type,error_message,query_source)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, "r_"+id, 0, sid, fxModel, ts.UnixMilli(), in, 0, cr, 0, 0,
		"t", "completed", nil, nil, qs)
	if err != nil {
		t.Fatal(err)
	}
}

// 用例 A（compact 豁免）：邻居 150K + compact 行 380K/cr=377344
// （380K>300K 且 >2.2×150K=330K，无豁免必判 partial 幻影，真库实测
// in=379K 离 pure 阈值仅差 87 tokens 即此形态）→ 断言豁免后真实口径
// token 统计包含该行；对照组同数据置空 QuerySource 应判 partial（证明
// 豁免生效而非判别式失效）。
func TestPhantomCompactExempt(t *testing.T) {
	db, close := miniMU(t)
	defer close()
	base := time.Date(2026, 9, 9, 10, 0, 0, 0, time.Local)
	mustMU(t, db, "n1", "sess_c", base, 150000, 149000, "main_turn")
	mustMU(t, db, "c1", "sess_c", base.Add(time.Minute), 380000, 377344, "compact")

	rows, err := loadUsageIn(db, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var c1 *usageRow
	for i := range rows { // SELECT 无 ORDER BY，按 ID 定位禁依赖返回序
		if rows[i].ID == "c1" {
			c1 = &rows[i]
		}
	}
	if c1 == nil || c1.QuerySource != "compact" {
		t.Fatalf("loadUsageIn 未拉取 query_source 列: %+v", rows)
	}
	phans := detectPhantoms(rows, nil)
	if len(phans) != 0 {
		t.Fatalf("compact 行应豁免不判幻影: %+v", phans)
	}
	stats := computeSessionStats(rows, phans, nil, nil)
	if st := stats["sess_c"]; st == nil || st.inTotal != 530000 {
		t.Fatalf("compact 行应计入真实口径 inTotal=530000: %+v", stats["sess_c"])
	}
	// 对照组：同数据非 compact（=修复前信号闲置形态）→ partial 幻影命中。
	c1.QuerySource = ""
	if ph := detectPhantoms(rows, nil); len(ph) != 1 || ph["c1"].pure {
		t.Fatalf("对照组应判 partial 幻影: %+v", ph)
	}
}

// 用例 B（午夜哨兵）：窗口首行 900K/cr=899000，后邻居 400K。有哨兵（昨夜
// 900K）时首行不满足 >2.2×900K → 识破连续大会话不剔；对照组传 nil 哨兵
// 复现旧行为（单邻比 900K>2.2×400K 判 pure 幻影），证明哨兵真实生效。
func TestPhantomMidnightSentinel(t *testing.T) {
	mkRows := func() []usageRow {
		base := time.Date(2026, 9, 9, 0, 5, 0, 0, time.Local)
		return []usageRow{
			{ID: "today1", SessionID: "sess_mid", StartedAt: base.UnixMilli(),
				InputTokens: 900000, CacheReadTokens: 899000},
			{ID: "today2", SessionID: "sess_mid",
				StartedAt:   base.Add(time.Minute).UnixMilli(),
				InputTokens: 400000, CacheReadTokens: 399000},
		}
	}
	sent := map[string]usageRow{"sess_mid": {ID: "yest", SessionID: "sess_mid",
		InputTokens: 900000, CacheReadTokens: 899000}}

	if ph := detectPhantoms(mkRows(), sent); len(ph) != 0 {
		t.Fatalf("有哨兵应识破连续大会话不剔: %+v", ph)
	}
	if ph := detectPhantoms(mkRows(), nil); len(ph) != 1 || !ph["today1"].pure {
		t.Fatalf("无哨兵对照应复现旧行为剔 pure 幻影: %+v", ph)
	}
}

// 哨兵伴随查询：窗口前最后一行入选（同会话多行取 MAX）、仅窗口内行与会话
// 不入选、仅窗口前行也入选（供跨窗口判定按需取用）；nil 窗口返 nil。
func TestLoadSentinels(t *testing.T) {
	db, close := miniMU(t)
	defer close()
	day := time.Date(2026, 9, 9, 0, 0, 0, 0, time.Local)
	mustMU(t, db, "a1", "sess_a", day.Add(-2*time.Hour), 50000, 49000, "main_turn")
	mustMU(t, db, "a2", "sess_a", day.Add(-1*time.Hour), 90000, 89000, "main_turn")
	mustMU(t, db, "a3", "sess_a", day.Add(10*time.Minute), 10000, 9000, "main_turn")
	mustMU(t, db, "b1", "sess_b", day.Add(20*time.Minute), 20000, 19000, "main_turn")
	mustMU(t, db, "c1", "sess_c", day.Add(-30*time.Minute), 950000, 949000, "main_turn")

	sent, err := loadSentinels(db, &day)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 {
		t.Fatalf("哨兵会话数=%d want 2(sess_a/sess_c): %+v", len(sent), sent)
	}
	if s := sent["sess_a"]; s.ID != "a2" || s.InputTokens != 90000 {
		t.Fatalf("sess_a 哨兵应取窗口前最后一行 a2: %+v", s)
	}
	if s, ok := sent["sess_b"]; ok {
		t.Fatalf("sess_b 窗口前无行不应有哨兵: %+v", s)
	}
	if s := sent["sess_c"]; s.InputTokens != 950000 {
		t.Fatalf("sess_c 哨兵: %+v", s)
	}
	if nilSent, err := loadSentinels(db, nil); err != nil || nilSent != nil {
		t.Fatalf("nil 窗口应无哨兵: %+v, %v", nilSent, err)
	}
}
