package analyze

// perfquery_test.go 覆盖 PerfTrend（奇/偶样本线性插值、同值样本、cancelled
// 排除、零样本日 null、cache_rate 全行 Σ/Σ 口径、旧库缺 perf 列 fail-open、
// days=0 全部模式）与 DirsTop（目录聚合/top 截断/确定性排序/短路径截断/
// 缺 directory 列 fail-open）。时间相对"今天"构造（与 dateOf 同源）。

import (
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// createPerfTables 建满足 verifySchema 五表探测的 mini schema，model_usage
// 额外带 duration_ms/time_to_first_token_ms（perf 路径探测的列）。
func createPerfTables(t *testing.T, db *sql.DB, withPerfCols bool) {
	t.Helper()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表 %q: %v", q, err)
		}
	}
	perfCols := ""
	if withPerfCols {
		perfCols = ", duration_ms INTEGER, time_to_first_token_ms INTEGER"
	}
	exec(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT` + perfCols + `)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
}

func TestPerfTrend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	createPerfTables(t, db, true)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	add := func(id, sid string, ts time.Time, status string, dur, ttft, in, cr int64) {
		var d, tf any
		if dur >= 0 {
			d = dur
		}
		if ttft >= 0 {
			tf = ttft
		}
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,model_id,
			started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message,
			duration_ms,time_to_first_token_ms)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, 1, sid, "GLM-5.3", ts.UnixMilli(), in, 10, cr, 0, 0, "t_"+id, status, nil, nil, d, tf)
	}

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	at := func(dayOffset, h int) time.Time {
		return today.AddDate(0, 0, dayOffset).Add(time.Duration(h) * time.Hour)
	}

	// 昨天：奇数样本 5 行 completed（100..500 递增）——p50=300（真中位），
	// p90 线性插值 rank=0.9*4=3.6 → 400+0.6*(500-400)=460；ttft 偶数样本
	// 4 行（1000,2000,3000,4000）——p50=(2000+3000)/2=2500。
	for i, dur := range []int64{100, 200, 300, 400, 500} {
		add("y"+string(rune('a'+i)), "s1", at(-1, 1+i), "completed", dur, 0, 1000, 900)
	}
	// ttft 需 >0 才进样本：插入 id 为 ya..ye（无下划线），回填 4 行
	// （1000,2000,3000,4000），最终 ttft 样本=4 行。
	must(`UPDATE model_usage SET time_to_first_token_ms=1000 WHERE id='ya'`)
	must(`UPDATE model_usage SET time_to_first_token_ms=2000 WHERE id='yb'`)
	must(`UPDATE model_usage SET time_to_first_token_ms=3000 WHERE id='yd'`)
	must(`UPDATE model_usage SET time_to_first_token_ms=4000 WHERE id='yc'`)
	// cancelled 行：时长 9999 不得进分位；tokens 计入 cache_rate（全行口径）。
	add("yc_x", "s1", at(-1, 8), "cancelled", 9999, 5000, 1000, 1000)
	// completed 但 duration<=0 与 NULL：计入 samples、不进分位样本。
	add("y_z0", "s1", at(-1, 9), "completed", 0, -1, 0, 0)
	add("y_zn", "s1", at(-1, 10), "completed", -1, -1, 0, 0) // -1 传 NULL

	// 前天：同值样本（全部 200ms）——p50=p90=200；cache_rate Σ/Σ 手算：
	// input Σ=3000、cache_read Σ=2400 → 0.8。注意本组逐行平均
	// (0.9+0.9+0.6)/3 恰也=0.8，区分不了两口径——真正的逐行平均
	// 反证锚点是昨日 y1 断言（Σ/Σ=5500/6000≈0.9167 vs 逐行平均≈0.786）。
	add("y2_a", "s2", at(-2, 1), "completed", 200, 100, 1000, 900)
	add("y2_b", "s2", at(-2, 2), "completed", 200, 100, 1000, 900)
	add("y2_c", "s2", at(-2, 3), "completed", 200, 100, 1000, 600)
	db.Close() // 写完即关：查询侧 retryZCode 以只读 DSN 重开

	got, err := PerfTrend(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("days=3 应 3 行, got %d", len(got))
	}
	y1, y2 := got[1], got[0] // 升序：[0]=前天 [1]=昨天 [2]=今天（零样本日）
	if y1.Date != today.AddDate(0, 0, -1).Format("2006-01-02") {
		t.Fatalf("中间日应昨天, got %s", y1.Date)
	}
	if y1.P50 == nil || y1.P90 == nil || y1.TTFTP50 == nil {
		t.Fatalf("昨日分位不应为 null: %+v", y1)
	}
	if *y1.P50 != 300 {
		t.Errorf("p50=%v 期望 300（奇数样本真中位）", *y1.P50)
	}
	if math.Abs(*y1.P90-460) > 1e-9 {
		t.Errorf("p90=%v 期望 460（rank=3.6 线性插值）", *y1.P90)
	}
	if *y1.TTFTP50 != 2500 {
		t.Errorf("ttft_p50=%v 期望 2500（偶数样本中间均值）", *y1.TTFTP50)
	}
	if y1.Samples != 7 { // 5 正常 + duration<=0/NULL 两行
		t.Errorf("samples=%d 期望 7（completed 行数，含 duration<=0）", y1.Samples)
	}
	// 昨日 cache_rate 全行口径：Σin=5*1000+1000+0+0=6000，
	// Σcr=5*900+1000=5500 → 0.91666…（cancelled 行计入）。
	if y1.CacheRate == nil || math.Abs(*y1.CacheRate-5500.0/6000.0) > 1e-9 {
		t.Errorf("cache_rate=%v 期望 %v（cancelled 行 tokens 计入）", y1.CacheRate, 5500.0/6000.0)
	}
	// 前天：同值分位 + Σ/Σ cache_rate=2400/3000=0.8。
	if y2.P50 == nil || *y2.P50 != 200 || *y2.P90 != 200 {
		t.Errorf("同值样本 p50/p90 应均 200: %+v", y2)
	}
	if y2.CacheRate == nil || math.Abs(*y2.CacheRate-0.8) > 1e-9 {
		t.Errorf("cache_rate=%v 期望 0.8（Σ/Σ 口径）", y2.CacheRate)
	}

	// 今日零样本（未插行）：全 null/0——数值 0 会冒充真实观测。
	if d := got[2]; d.P50 != nil || d.P90 != nil || d.TTFTP50 != nil || d.CacheRate != nil || d.Samples != 0 {
		t.Errorf("今日零样本应全 null/0: %+v", d)
	}

	// days=0（全部）：从最早数据日（前天）起 3 天。
	got0, err := PerfTrend(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got0) != 3 {
		t.Fatalf("days=0 应从最早数据日起 3 行, got %d", len(got0))
	}
}

// TestPerfTrendMissingPerfCols：旧库无 duration_ms/ttft 列——分位 null、
// cache_rate/samples 正常（fail-open 口径）。
func TestPerfTrendMissingPerfCols(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	createPerfTables(t, db, false)
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	if _, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
		model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
		cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
		VALUES('m1','r1',1,'s1','GLM-5.3',?,1000,10,900,0,0,'t1','completed',NULL,NULL)`,
		today.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	got, err := PerfTrend(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("应 1 行, got %d", len(got))
	}
	d := got[0]
	if d.P50 != nil || d.P90 != nil || d.TTFTP50 != nil {
		t.Errorf("缺 perf 列分位应 null: %+v", d)
	}
	if d.Samples != 1 {
		t.Errorf("samples=%d 期望 1", d.Samples)
	}
	if d.CacheRate == nil || math.Abs(*d.CacheRate-0.9) > 1e-9 {
		t.Errorf("cache_rate=%v 期望 0.9", d.CacheRate)
	}
}

func TestDirsTop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	createPerfTables(t, db, true)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	ts := today.Add(time.Hour)
	addMU := func(id, sid string, in int64) {
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,model_id,
			started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, 1, sid, "GLM-5.3", ts.UnixMilli(), in, 10, 0, 0, 0, "t_"+id, "completed", nil, nil)
	}
	addSess := func(id, dir string) {
		must(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			id, "t", "C:/w", dir, ts.UnixMilli())
	}
	// 目录 A：2 会话 3 行（含非 completed 计 requests）=in 3000。
	addSess("s1", `F:\code\proj`)
	addSess("s2", `F:\code\proj`)
	addMU("m1", "s1", 1000)
	addMU("m2", "s1", 1000)
	addMU("m3", "s2", 1000)
	must(`UPDATE model_usage SET status='cancelled' WHERE id='m3'`) // requests 仍计
	// 目录 B：1 会话 1 行 =in 2000（长尾段：26 字符，>18 触发截中间）。
	longTail := "averyveryverylongdirname"
	addSess("s3", "D:/work/"+longTail)
	addMU("m4", "s3", 2000)
	// 目录 C：无 session 行（LEFT JOIN 保住）=in 500。
	addMU("m5", "s_ghost", 500)
	db.Close()

	dirs, totalIn, err := DirsTop(path, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if totalIn != 5500 {
		t.Errorf("total_in=%d 期望 5500", totalIn)
	}
	if len(dirs) != 3 {
		t.Fatalf("应 3 目录, got %d: %+v", len(dirs), dirs)
	}
	// in 降序：A(3000) > B(2000) > ""(500)。
	if dirs[0].Dir != `F:\code\proj` || dirs[0].Short != "proj" {
		t.Errorf("top1=%+v 期望 proj 目录", dirs[0])
	}
	if dirs[0].Requests != 3 || dirs[0].Sessions != 2 {
		t.Errorf("top1 requests/sessions=%d/%d 期望 3/2", dirs[0].Requests, dirs[0].Sessions)
	}
	if dirs[1].Short != "averyver…ngdirname" { // 24 字符：头8+…+尾9
		t.Errorf("长尾段截断=%q", dirs[1].Short)
	}
	if dirs[2].Dir != "" { // ghost 会话（LEFT JOIN 命中 NULL→''）
		t.Errorf("无 session 行应归空目录: %+v", dirs[2])
	}

	// top 截断：topN=2 时 ghost 目录出局但 total_in 不变。
	dirs2, total2, err := DirsTop(path, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs2) != 2 || total2 != 5500 {
		t.Errorf("topN=2: len=%d total=%d 期望 2/5500", len(dirs2), total2)
	}
}

// TestDirsTopNoDirCol：旧库 session 无 directory 列——全归 ""（fail-open）。
func TestDirsTopNoDirCol(t *testing.T) {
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
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, time_created INTEGER)`) // 无 directory
	exec(`CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
	now := time.Now()
	ts := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).Add(time.Hour)
	if _, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
		model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
		cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
		VALUES('m1','r1',1,'s1','GLM-5.3',?,100,1,0,0,0,'t1','completed',NULL,NULL)`,
		ts.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	db.Close()
	dirs, _, err := DirsTop(path, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 1 || dirs[0].Dir != "" || dirs[0].In != 100 {
		t.Fatalf("缺 directory 列应归空目录: %+v", dirs)
	}
}

// TestShortDirTail：短路径规格（尾段、>18 rune 截中间、边界回退）。
func TestShortDirTail(t *testing.T) {
	cases := []struct{ in, want string }{
		{`F:\code\proj`, "proj"},
		{"D:/work/proj", "proj"},
		{"D:/work/" + "averyveryverylongdirname", "averyver…ngdirname"}, // 24 rune：头8+…+尾9
		{"short", "short"},       // 无分隔符：整串即尾段
		{"D:/work/", "D:/work/"}, // 尾段空回退原串
		{"", ""},
		{strings.Repeat("中", 19), strings.Repeat("中", 8) + "…" + strings.Repeat("中", 9)}, // rune 计非字节
	}
	for _, c := range cases {
		if got := shortDirTail(c.in); got != c.want {
			t.Errorf("shortDirTail(%q)=%q 期望 %q", c.in, got, c.want)
		}
	}
}

// TestPercentile：分位口径锚点（线性插值 type-7）。
func TestPercentile(t *testing.T) {
	odd := []int64{10, 20, 30, 40, 50}
	if p := percentile(odd, 0.5); p != 30 {
		t.Errorf("奇数 p50=%v 期望 30", p)
	}
	if p := percentile(odd, 0.9); math.Abs(p-46) > 1e-9 { // rank 3.6 → 40+0.6*10
		t.Errorf("奇数 p90=%v 期望 46", p)
	}
	even := []int64{10, 20, 30, 40}
	if p := percentile(even, 0.5); p != 25 { // (20+30)/2
		t.Errorf("偶数 p50=%v 期望 25", p)
	}
	if p := percentile(even, 0.0); p != 10 {
		t.Errorf("p0=%v 期望 10（最小值）", p)
	}
	if p := percentile(even, 1.0); p != 40 {
		t.Errorf("p100=%v 期望 40（最大值）", p)
	}
	same := []int64{7, 7, 7}
	if p := percentile(same, 0.9); p != 7 {
		t.Errorf("同值 p90=%v 期望 7", p)
	}
}
