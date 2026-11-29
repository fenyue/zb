package analyze

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// —— signatureOf 归一化单元用例（规则顺序：引号→小写→路径→hex→数字→空白→截断）。

func TestSignatureOf(t *testing.T) {
	cases := []struct{ in, want string }{
		// 原文保持（仅小写+空白折叠）。
		{"File has not been read yet", "file has not been read yet"},
		// 前后引号剥除。
		{`"Plan mode only allows read-only, non-destructive tools"`,
			"plan mode only allows read-only, non-destructive tools"},
		// Windows 路径（反斜杠/正斜杠同归一）。
		{"Cannot read C:\\Users\\user\\zb\\main.go: no such file", "cannot read <path>: no such file"},
		{"Cannot read c:/Users/user/zb/other.go: no such file", "cannot read <path>: no such file"},
		// Unix 路径与 ~。
		{"open /tmp/build123/output.txt failed", "open <path> failed"},
		{"cannot stat ~/project/x.md", "cannot stat <path>"},
		// ≥8 位 hex → <hex>；短 hex 保留。
		{"commit deadbeef1234 not found", "commit <hex> not found"},
		{"hex abc123 kept", "hex abc123 kept"},
		// 纯数字 → <num>（粘连字母的数字非纯数字，按原文保留）。
		{"timeout after 30000ms retry 3", "timeout after 30000ms retry <num>"},
		// 连续空白折叠。
		{"a\n\t b   c", "a b c"},
		// 组合：路径+数字+hex 同串。
		{"C:\\x\\f9abcdef.txt read 42 times", "<path> read <num> times"},
		// URL 不被盘符规则误吃（"s:" 前是字母）。
		{"fetch https://example.com failed", "fetch https://example.com failed"},
	}
	for _, c := range cases {
		if got := signatureOf(c.in); got != c.want {
			t.Errorf("signatureOf(%q)=%q want %q", c.in, got, c.want)
		}
	}
	// 截断：121 rune 输入 → 120 rune 签名（z 非 hex 字符，避免被 <hex> 归并）。
	long := strings.Repeat("z", 121)
	if got := signatureOf(long); len([]rune(got)) != signatureMaxRunes {
		t.Errorf("截断后 rune 数=%d want %d", len([]rune(got)), signatureMaxRunes)
	}
}

func TestSuggestShard(t *testing.T) {
	cases := []struct{ in, want string }{
		{"MSYS path conversion broke regex", "windows"},          // MSYS 优先于 bash 族
		{"git bash: command not found", "windows"},               // git bash 含 bash，windows 先判
		{"bash: sed -i works differently on macOS", "toolchain"}, //
		{"awk: syntax error near line 3", "toolchain"},           //
		{"Edit tool failed: string not found", "zcode"},          //
		{"Agent not found: general-purpose", "zcode"},            //
		{"File has not been read yet. Write it first.", "zcode"}, // 含 write
		{"Connection reset by peer", "general"},                  // 默认
	}
	for _, c := range cases {
		if got := suggestShard(c.in); got != c.want {
			t.Errorf("suggestShard(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

// —— 聚类集成：3 条同签名（不同原始文本）+ 1 条孤例 + 跨窗口累计/幂等。

const (
	clkSess1 = "sess_clk_1"
	clkSess2 = "sess_clk_2"
	// 3 条同签名材料：路径/数字不同，归一化后同一签名。
	clkErrA1 = `Cannot read C:\Users\user\zb\main.go: file not found`
	clkErrA2 = `Cannot read C:\Users\user\zb\util.go: file not found`
	clkErrA3 = `Cannot read c:/Users/other/project/x.go: file not found`
	clkSig   = "cannot read <path>: file not found"
	// 孤例（默认阈值 3 不入簇）。
	clkErrB = "Plan mode only allows read-only, non-destructive tools"
	// 窗口 2（09-10）材料：同签名再 3 条，验证跨窗口累计。
	clkErrC = `Cannot read D:\work\z\file.go: file not found`
)

// buildClusterFixture 建只含 part 表数据的 mini db（model_usage 空表：
// 用量阶段零行合法，聚类阶段不依赖 usage）。
func buildClusterFixture(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表 %q: %v", q, err)
		}
	}
	exec(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	// tool_usage 空（schema fail-closed 白名单要求表存在；part 错误全部走补充源）。
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	must(`INSERT INTO session(id,title,path,time_created) VALUES(?,?,?,?)`,
		clkSess1, "聚类会话一", "C:/w", time.Date(2026, 9, 9, 10, 0, 0, 0, time.Local).UnixMilli())
	must(`INSERT INTO session(id,title,path,time_created) VALUES(?,?,?,?)`,
		clkSess2, "聚类会话二", "C:/w", time.Date(2026, 9, 10, 10, 0, 0, 0, time.Local).UnixMilli())

	toolErr := func(tool, text string) string {
		b, err := json.Marshal(map[string]any{
			"type": "tool", "callID": "c1", "tool": tool,
			"state": map[string]any{"status": "error", "error": text, "input": map[string]any{}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	addPart := func(id, sid string, ts time.Time, data string, seq int) {
		must(`INSERT INTO part(id,message_id,session_id,time_created,data,sequence) VALUES(?,?,?,?,?,?)`,
			id, "m_"+id, sid, ts.UnixMilli(), data, seq)
	}
	d9 := time.Date(2026, 9, 9, 11, 0, 0, 0, time.Local)
	d10 := time.Date(2026, 9, 10, 12, 0, 0, 0, time.Local)
	// 窗口 1（09-09）：A1×2（同会话）+ A3（另一会话）同签名；B 孤例。
	addPart("k1", clkSess1, d9, toolErr("Read", clkErrA1), 1)
	addPart("k2", clkSess1, d9.Add(time.Minute), toolErr("Read", clkErrA1), 2)
	addPart("k3", clkSess2, d9.Add(2*time.Minute), toolErr("Read", clkErrA3), 3)
	addPart("k4", clkSess1, d9.Add(3*time.Minute), toolErr("Edit", clkErrB), 4)
	// 窗口 2（09-10）：同签名 C×3（阈值为窗口内计数，3≥3）。
	addPart("k5", clkSess2, d10, toolErr("Read", clkErrC), 5)
	addPart("k6", clkSess2, d10.Add(time.Minute), toolErr("Read", clkErrC), 6)
	addPart("k7", clkSess2, d10.Add(2*time.Minute), toolErr("Read", clkErrC), 7)
	return path
}

func clkOpts(fdb, dataDir string, sinceDay, untilDay, clusterMin int) Options {
	return Options{
		Since:      time.Date(2026, 9, sinceDay, 0, 0, 0, 0, time.Local),
		Until:      time.Date(2026, 9, untilDay, 0, 0, 0, 0, time.Local),
		ZCodeDB:    fdb,
		DataDir:    dataDir,
		ClusterMin: clusterMin,
	}
}

func dumpCandidates(t *testing.T, dataDir string) string {
	t.Helper()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cands, err := st.ListCandidates("")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, c := range cands {
		b.WriteString(c.Signature + "|" + c.SourceSession + "|" + c.Status + "|" + c.Draft + "\n")
	}
	return b.String()
}

func TestClusterCandidates(t *testing.T) {
	tmp := t.TempDir()
	fdb := buildClusterFixture(t, tmp)
	dataDir := filepath.Join(tmp, "data")

	// 窗口 1（默认阈值 3）：恰 1 签名达阈（孤例 B 不入簇）。
	res, err := Run(clkOpts(fdb, dataDir, 9, 10, 0)) // ClusterMin=0 → 默认 3
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Cluster == nil || res.Cluster.Signatures != 1 || res.Cluster.Candidates != 1 {
		t.Fatalf("cluster=%+v want signatures=1 candidates=1", res.Cluster)
	}
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cands, err := st.ListCandidates(store.CandStatusCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 {
		t.Fatalf("candidate 数=%d want 1: %+v", len(cands), cands)
	}
	c := cands[0]
	if c.Signature != clkSig {
		t.Errorf("signature=%q want %q", c.Signature, clkSig)
	}
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		t.Fatal(err)
	}
	// 代表原文=出现次数最多者：A1 出现 2 次 > A3 1 次。
	if d.Representative != clkErrA1 {
		t.Errorf("representative=%q want %q", d.Representative, clkErrA1)
	}
	if d.Count != 3 {
		t.Errorf("count=%d want 3", d.Count)
	}
	if len(d.Sessions) != 2 || d.Sessions[0] != clkSess1 || d.Sessions[1] != clkSess2 {
		t.Errorf("sessions=%v want [%s %s]", d.Sessions, clkSess1, clkSess2)
	}
	if d.FirstSeen != "2026-09-09" || d.LastSeen != "2026-09-09" {
		t.Errorf("时间线=%s~%s want 2026-09-09~2026-09-09", d.FirstSeen, d.LastSeen)
	}
	if d.SuggestedShard != "general" {
		t.Errorf("suggested_shard=%q want general", d.SuggestedShard)
	}
	if len(d.WindowCounts) != 1 || d.WindowCounts["2026-09-09~2026-09-09"] != 3 {
		t.Errorf("window_counts=%v", d.WindowCounts)
	}

	// 幂等：同窗口重跑，candidate 全量内容不变，Result.Cluster 稳定。
	d1 := dumpCandidates(t, dataDir)
	res2, err := Run(clkOpts(fdb, dataDir, 9, 10, 0))
	if err != nil {
		t.Fatal(err)
	}
	if j1, j2 := mustJSON(t, res), mustJSON(t, res2); j1 != j2 {
		t.Errorf("重跑 Result 漂移:\n%s\nvs\n%s", j1, j2)
	}
	if d2 := dumpCandidates(t, dataDir); d2 != d1 {
		t.Errorf("同窗口重跑 candidate 漂移:\n%s\nvs\n%s", d1, d2)
	}

	// 跨窗口累计：窗口 2（09-10）同签名 3 条 → count 3+3=6，窗口键 2 个，
	// last_seen 推进到 09-10，代表原文更新为窗口 2 最频繁原文。
	if _, err := Run(clkOpts(fdb, dataDir, 10, 11, 0)); err != nil {
		t.Fatal(err)
	}
	cands, err = st.ListCandidates(store.CandStatusCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 {
		t.Fatalf("跨窗口后 candidate 数=%d want 1", len(cands))
	}
	if err := json.Unmarshal([]byte(cands[0].Draft), &d); err != nil {
		t.Fatal(err)
	}
	if d.Count != 6 {
		t.Errorf("跨窗口 count=%d want 6", d.Count)
	}
	if len(d.WindowCounts) != 2 || d.WindowCounts["2026-09-10~2026-09-10"] != 3 {
		t.Errorf("跨窗口 window_counts=%v", d.WindowCounts)
	}
	if d.LastSeen != "2026-09-10" || d.FirstSeen != "2026-09-09" {
		t.Errorf("跨窗口时间线=%s~%s", d.FirstSeen, d.LastSeen)
	}
	if d.Representative != clkErrC {
		t.Errorf("跨窗口 representative=%q want %q", d.Representative, clkErrC)
	}
	// 重跑窗口 1：其窗口键覆盖同值（3），不动窗口 2 的贡献 → count 仍 6。
	if _, err := Run(clkOpts(fdb, dataDir, 9, 10, 0)); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(cands[0].Draft), &d); err != nil {
		t.Fatal(err)
	}
	if d.Count != 6 {
		t.Errorf("重跑窗口 1 后 count=%d want 6（跨窗口累计不被重跑冲掉）", d.Count)
	}
}

// TestClusterMinThreshold：阈值 4（3 条不足）与 1（孤例也入簇）。
func TestClusterMinThreshold(t *testing.T) {
	for _, tc := range []struct {
		min, wantCands int
	}{
		{4, 0}, // 3 条同签名 < 4
		{1, 2}, // 同签名 3 条 + 孤例 1 条均入簇
	} {
		tmp := t.TempDir()
		fdb := buildClusterFixture(t, tmp)
		dataDir := filepath.Join(tmp, "data")
		res, err := Run(clkOpts(fdb, dataDir, 9, 10, tc.min))
		if err != nil {
			t.Fatalf("min=%d Run: %v", tc.min, err)
		}
		if res.Cluster.Signatures != tc.wantCands {
			t.Errorf("min=%d signatures=%d want %d", tc.min, res.Cluster.Signatures, tc.wantCands)
		}
		st, err := store.Open(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		st.Close()
		if got := strings.Count(dumpCandidates(t, dataDir), "\n"); got != tc.wantCands {
			t.Errorf("min=%d candidate 行数=%d want %d", tc.min, got, tc.wantCands)
		}
	}
}

// —— 截断不泄漏进聚类签名（2026-09-13 修复回归守卫）。 ——

// TestErrMaxRunesNotBelowSignatureMax：常量级不变量——errMaxRunes ≥
// signatureMaxRunes。违反时 Message 截断先于签名发生，全文长度落在
// (signatureMaxRunes, errMaxRunes] 或归一膨胀跨过 errMaxRunes 的错误因
// 运行版本不同产生不同签名 → 同错误分两簇（实证：签名 114 vs 110）。
func TestErrMaxRunesNotBelowSignatureMax(t *testing.T) {
	if errMaxRunes < signatureMaxRunes {
		t.Fatalf("不变量破坏：errMaxRunes=%d 必须 ≥ signatureMaxRunes=%d"+
			"（Message 截断泄漏进聚类签名 → 同错误分簇）", errMaxRunes, signatureMaxRunes)
	}
}

// TestSignatureStableUnderMessageTruncation：签名从 Message（截断后）
// 派生——errMaxRunes ≥ signatureMaxRunes 时 signatureOf(Message) ≡
// signatureOf(全文)：签名归一是膨胀性替换（数字→<num> 等），其前 120
// 输出 rune 只依赖输入前 120 rune，完整保留在截断前缀内。
func TestSignatureStableUnderMessageTruncation(t *testing.T) {
	// 三档归一前文本（字母避开 a-f 防 hex 归并干扰）：
	// (a) 114 rune<120（旧 errMaxRunes=110 时被截 110 → 签名分裂实证形态）；
	// (b) 200 rune>120（两链路同取前 120 前缀）；
	// (c) 数字→<num> 膨胀（膨胀发生在两链路截断之后，须作用于相同前缀）。
	texts := []string{
		strings.Repeat("z", 114),
		strings.Repeat("w", 200),
		strings.Repeat("retry 7 ", 40), // 320 rune 原文，膨胀后超 120
	}
	for _, full := range texts {
		msg := truncateRunes(full, errMaxRunes) // Message 生成路径
		if got, want := signatureOf(msg), signatureOf(full); got != want {
			t.Errorf("全文 %d rune：截断链签名 %q != 全文链签名 %q",
				len([]rune(full)), got, want)
		}
	}
}
