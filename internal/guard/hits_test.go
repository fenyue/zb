// hits_test.go：RecordHit 探针标记（probe，2026-11-13）两态——环境变量
// ZB_GUARD_PROBE 置位/不置位/非"1"宽松值，与序列化契约（probe=true 才落
// 字段；非探针行无 probe 键=旧行形态，读取侧零迁移）。零真实环境：留痕落
// t.TempDir()，不触真实数据根。
package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recordProbeHit 临时文件跑一次 RecordHit，返回末行原始 JSON 与解码 map。
func recordProbeHit(t *testing.T) (string, map[string]any) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "guard-hits.jsonl")
	RecordHit(p, "R-write", "deny", []string{`F:\tmp\x`}, "proj", "go test", "cwd", "sess", "raw")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读留痕: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 1 {
		t.Fatalf("行数=%d, want 1（raw=%q）", len(lines), b)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("解码行 %q: %v", lines[0], err)
	}
	return lines[0], m
}

// TestRecordHitProbeEnvSet 置位 ZB_GUARD_PROBE=1 → probe=true 落盘。
func TestRecordHitProbeEnvSet(t *testing.T) {
	t.Setenv(ProbeEnvVar, "1")
	raw, m := recordProbeHit(t)
	if v, ok := m["probe"].(bool); !ok || !v {
		t.Fatalf("probe=%v, want true（raw=%s）", m["probe"], raw)
	}
}

// TestRecordHitProbeEnvLoose 宽松判定：值非空即真——非"1"值（如 yes）也
// 标记，防探针脚本拼值形态差异漏标（漏标代价=探针命中混入真实拦截统计）。
func TestRecordHitProbeEnvLoose(t *testing.T) {
	t.Setenv(ProbeEnvVar, "yes")
	_, m := recordProbeHit(t)
	if v, _ := m["probe"].(bool); !v {
		t.Fatalf("probe=%v, want true（非空值宽松判定）", m["probe"])
	}
}

// TestRecordHitNoProbe 不置位（显式清空防外部环境泄漏）→ 不写 probe 字段
// （omitempty，旧行形态）。
func TestRecordHitNoProbe(t *testing.T) {
	t.Setenv(ProbeEnvVar, "")
	raw, m := recordProbeHit(t)
	if _, ok := m["probe"]; ok {
		t.Fatalf("非探针行不应含 probe 字段（raw=%s）", raw)
	}
}
