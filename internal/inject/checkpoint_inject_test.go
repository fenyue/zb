package inject

// checkpoint 注入金样（M2 工程规范 6，验收 3/10）：SessionStart 尾段/compact
// 全文渲染段 × 有 db/无 db 四金样快照（纯函数逐字节，防字段改名悄悄破坏
// 续接链）+CompactCheckpoint 集成行为（关键行/前缀+回落指针+dedup 幂等）+
// 未知 payload 版本降级（验收 9）。全假根 t.TempDir 台账库，零真实环境
// （无 db 路径断言绝不新建库文件）。

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// cpSeedFixed 固定 ts/字段的 v1 checkpoint 行（金样确定性锚点）。
func cpSeedFixed(t *testing.T, dataDir, root string) *ledger.CheckpointRow {
	t.Helper()
	st, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 11, 16, 15, 30, 5, 0, time.UTC)
	err = st.WriteCheckpoint(ledger.Checkpoint{
		Kind: "stop", Narrative: "M1 落库完成，M2 接线中",
		PlanPath: filepath.Join(root, "task", "2026-11-16-m2.md"),
		GitHead:  "abcd1234ef567890", SessionID: "sess-g", Dirty: 2, Ts: ts,
	}, ledger.StopDedupKey("sess-g", "abcd1234", ts))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	row, err := ledger.ReadLatestCheckpoint(ledger.DBPath(dataDir, root))
	if err != nil || row == nil {
		t.Fatalf("seed 读回: row=%v err=%v", row, err)
	}
	return row
}

// assertNoDBCreated 无 db 路径红线：ledger 目录不得被注入路径新建。
func assertNoDBCreated(t *testing.T, dataDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dataDir, "ledger")); !os.IsNotExist(err) {
		t.Fatalf("无 db 路径不得新建库文件: %v", err)
	}
}

// TestGoldenTailWithDB 金样①：SessionStart 尾段（有 db）逐字节。
func TestGoldenTailWithDB(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	row := cpSeedFixed(t, dataDir, root)
	want := "# 最新续接点（台账库；注入≠已读）\n" +
		"2026-11-16 15:30 kind=stop git=abcd1234 脏2\n" +
		"叙事: M1 落库完成，M2 接线中\n" +
		"计划: 2026-11-16-m2.md"
	if got := CheckpointTail(row); got != want {
		t.Fatalf("金样失守:\n got=%q\nwant=%q", got, want)
	}
}

// TestGoldenTailNoDB 金样②：无 db → LatestForInject nil → 零追加 ""，
// 且不新建库。
func TestGoldenTailNoDB(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	if row := LatestForInject(dataDir, root); row != nil {
		t.Fatalf("无 db 应 nil: %+v", row)
	}
	if got := CheckpointTail(nil); got != "" {
		t.Fatalf("nil 行应渲染空: %q", got)
	}
	assertNoDBCreated(t, dataDir)
}

// TestGoldenFullWithDB 金样③：compact 全文（有 db）逐字节，≤15 行红线。
func TestGoldenFullWithDB(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	row := cpSeedFixed(t, dataDir, root)
	got := CheckpointFull(row)
	want := "# 续接点（台账库最新；注入≠已读，先按此恢复上下文）\n" +
		"#1 2026-11-16 15:30 kind=stop\n" +
		"M1 落库完成，M2 接线中\n" +
		"git: abcd1234（脏文件 2）\n" +
		"计划: 2026-11-16-m2.md"
	if got != want {
		t.Fatalf("金样失守:\n got=%q\nwant=%q", got, want)
	}
	if n := strings.Count(got, "\n") + 1; n > 15 {
		t.Fatalf("全文应 ≤15 行，实得 %d", n)
	}
}

// TestGoldenFullNoDB 金样④：无 db → CompactPointer 文件指针形态逐字节
// 回归（验收 3 空库形态），不新建库。
func TestGoldenFullNoDB(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	taskDir := filepath.Join(root, "task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "2026-11-16-plan.md"),
		[]byte("# p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := "上下文已压缩：先读 task/2026-11-16-plan.md 的「进度」「交接」节确认做到哪、下一步是什么，再继续。"
	if got := CompactCheckpoint(dataDir, root, "", io.Discard); got != want {
		t.Fatalf("无 db 应回落指针形态:\n got=%q\nwant=%q", got, want)
	}
	assertNoDBCreated(t, dataDir)
}

// TestCompactCheckpointIntegration 有 db 集成面：compact 顺笔落账（kind=
// compact 成为最新渲染行）+同分钟重入 dedup 幂等。
func TestCompactCheckpointIntegration(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	cpSeedFixed(t, dataDir, root) // 先种一条 stop
	m0 := time.Now()
	got := CompactCheckpoint(dataDir, root, "sess-c", io.Discard)
	if !strings.HasPrefix(got, "# 续接点（台账库最新；注入≠已读，先按此恢复上下文）") {
		t.Fatalf("应优先 db checkpoint 全文: %q", got)
	}
	if !strings.Contains(got, "kind=compact") {
		t.Fatalf("compact 机械态应成为最新渲染行: %q", got)
	}
	if strings.Contains(got, "M1 落库完成") {
		t.Fatalf("compact 行成为最新后不应再渲染旧 seed 叙事: %q", got)
	}
	if n := strings.Count(got, "\n") + 1; n > 15 {
		t.Fatalf("compact 全文应 ≤15 行，实得 %d", n)
	}
	// 同分钟重入：dedup 收敛仍 1 行 compact（跨分钟边界时分钟键不同属设计内，
	// 期望按两次调用实际跨越的分钟判定，避免整点附近 flaky）
	_ = CompactCheckpoint(dataDir, root, "sess-c", io.Discard)
	m1 := time.Now()
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, root), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Kind == "checkpoint" {
			n++
		}
	}
	want := 2 // seed stop 1 + compact 1（同分钟重入 dedup）
	if m0.Minute() != m1.Minute() || m0.Hour() != m1.Hour() || m0.Day() != m1.Day() {
		want = 3 // 两次调用跨分钟：分钟 dedup 键不同（设计内）
	}
	if n != want {
		t.Fatalf("checkpoint 行应 %d（seed+compact，跨分钟允许重复），实得 %d", want, n)
	}
}

// TestGoldenUnknownVersion 未知 payload 版本降级（验收 9）：Raw 原文+版本
// 未知注，不炸不丢。
func TestGoldenUnknownVersion(t *testing.T) {
	row := &ledger.CheckpointRow{Seq: 7, Ts: "2026-11-16T15:30:05Z",
		Raw: `{"v":99,"kind":"stop","narrative":"future"}`}
	wantFull := "# 续接点（台账库最新；payload 版本未知，原文如下；注入≠已读）\n" +
		`{"v":99,"kind":"stop","narrative":"future"}`
	if got := CheckpointFull(row); got != wantFull {
		t.Fatalf("Full 降级金样失守:\n got=%q\nwant=%q", got, wantFull)
	}
	wantTail := "# 最新续接点（台账库；payload 版本未知；注入≠已读）\n" +
		`{"v":99,"kind":"stop","narrative":"future"}`
	if got := CheckpointTail(row); got != wantTail {
		t.Fatalf("Tail 降级金样失守:\n got=%q\nwant=%q", got, wantTail)
	}
}

// TestSessionStartSessionID 双形态键解析（hookstop 同款）。
func TestSessionStartSessionID(t *testing.T) {
	cases := []struct {
		name, stdin, want string
	}{
		{"snake 键", `{"session_id":"s1","source":"compact"}`, "s1"},
		{"camel 键", `{"sessionId":"s2"}`, "s2"},
		{"snake 优先", `{"session_id":"s1","sessionId":"s2"}`, "s1"},
		{"缺失", `{"source":"compact"}`, ""},
		{"非 JSON", `broken`, ""},
		{"空输入", ``, ""},
	}
	for _, c := range cases {
		if got := SessionStartSessionID([]byte(c.stdin)); got != c.want {
			t.Fatalf("%s: got=%q want=%q", c.name, got, c.want)
		}
	}
}
