// guardhits_compress_test.go：guard-hits.jsonl 30 天行压缩测试——老行删 /
// 当日行留 / 坏行保留（fail-safe 宁多勿丢）；保留下限 1000 的全回补态不
// 重写文件；压缩后 RecordHit 可继续追加（格式无破坏）。零真实环境。
package ops

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
)

func TestCompressGuardHits(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	_ = r
	hitsPath := filepath.Join(filepath.Dir(dirs.Root), guardHitsFile)

	// 当日行 1002 条（>下限 1000：下限不触发，正常压缩）。
	freshTs := base.Add(-time.Hour).Format(time.RFC3339)
	var lines []string
	for i := 0; i < 1002; i++ {
		lines = append(lines, fmt.Sprintf(`{"ts":%q,"rule":"R-a","action":"deny"}`, freshTs))
	}
	oldTs := base.Add(-31 * 24 * time.Hour).Format(time.RFC3339)
	lines = append(lines,
		`{"ts":"`+oldTs+`","rule":"R-old","action":"deny"}`,
		`{"ts":"`+oldTs+`","rule":"R-old2","action":"ask"}`,
		`broken-line`,            // 坏行：保留（fail-safe）
		`{"rule":"no-ts-field"}`, // ts 缺失：同坏行保留
	)
	if err := os.WriteFile(hitsPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if n := compressGuardHits(hitsPath, base, func(string, ...any) {}); n != 2 {
		t.Fatalf("应剔 2 行（两条超期好行），得 %d", n)
	}
	b, err := os.ReadFile(hitsPath)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(got) != 1004 { // 1002 当日 + 2 坏行
		t.Fatalf("压缩后应剩 1004 行，得 %d", len(got))
	}
	badKept := 0
	for _, line := range got {
		if strings.Contains(line, "R-old") {
			t.Fatalf("超期行应被剔除：%q", line)
		}
		if !strings.HasPrefix(line, "{") || strings.Contains(line, "no-ts-field") {
			badKept++
		}
	}
	if badKept != 2 {
		t.Fatalf("两条坏行（broken-line/no-ts-field）应保留，实得 %d", badKept)
	}

	// 压缩后 RecordHit 继续追加（格式无破坏）：末行可解码且是新事件。
	guard.RecordHit(hitsPath, "R-new", "deny", nil, "proj", "cmd-x", "cwd-x", "sess", "raw")
	b, err = os.ReadFile(hitsPath)
	if err != nil {
		t.Fatal(err)
	}
	got = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(got) != 1005 {
		t.Fatalf("追加后应 1005 行，得 %d", len(got))
	}
	var last struct {
		Rule string `json:"rule"`
		Ts   string `json:"ts"`
	}
	if err := json.Unmarshal([]byte(got[len(got)-1]), &last); err != nil {
		t.Fatalf("末行应可解码: %v（%q）", err, got[len(got)-1])
	}
	if last.Rule != "R-new" || last.Ts == "" {
		t.Fatalf("末行应是 RecordHit 新行（rule/ts 完整），得 %+v", last)
	}
}

// TestCompressGuardHitsMinKeep：全文件皆超期好行（kept=0 < 下限）→ 全部
// 回补 → 零剔除不重写（内容逐字节不变）——防 ts 形态漂移后一次性清空。
func TestCompressGuardHitsMinKeep(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	_ = r
	hitsPath := filepath.Join(filepath.Dir(dirs.Root), guardHitsFile)
	oldTs := base.Add(-31 * 24 * time.Hour).Format(time.RFC3339)
	content := `{"ts":"` + oldTs + `","rule":"R-old"}` + "\n"
	if err := os.WriteFile(hitsPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := compressGuardHits(hitsPath, base, func(string, ...any) {}); n != 0 {
		t.Fatalf("kept<下限应全回补（零剔除），得 %d", n)
	}
	if after, _ := os.ReadFile(hitsPath); string(after) != content {
		t.Fatalf("全回补态禁重写文件: %q", string(after))
	}
}
