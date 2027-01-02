// hint_dedup_test.go：hint 按会话去重（M3）——同会话同条 hint 第 1/2 次
// 发射、第 3 次抑制；不同会话互不影响；无 session_id 不去重；状态文件损坏
// 仍发射（fail-open）且写回自愈；单条 7 天过期重置；512 条目上限丢最旧。
// 临时目录夹具，零真实环境。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
)

// dedupPayload 带会话标识的命中载荷（H-001 响应面签名，hintFixture 同款）。
func dedupPayload(sid string) string {
	return `{"tool_name":"Bash","tool_response":"sql: no such column: e.name","cwd":"F:/proj","session_id":"` + sid + `"}`
}

// h001Key 是 hintFixture 里 H-001 的去重身份键（ID + 规则指纹）。
func h001Key() string {
	return hintDedupKey(guard.Hint{ID: "H-001", Signature: "no such column",
		Context: "SQL 别名限定。zb query --kind lesson --q \"no such column\""})
}

// runHint 跑一次 hintRun，返回是否发射（stdout 非空）；exit 非零直接失败。
func runHint(t *testing.T, data, payload string) bool {
	t.Helper()
	var out bytes.Buffer
	if code := hintRun([]string{"--data", data}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("hint 恒 exit 0，得 %d（stdout=%q）", code, out.String())
	}
	return out.Len() > 0
}

// readHintSeen 直读状态文件（存在时）。
func readHintSeen(t *testing.T, data string) (hintSeenState, bool) {
	t.Helper()
	b, err := os.ReadFile(hintSeenPath(filepath.Dir(data)))
	if os.IsNotExist(err) {
		return hintSeenState{}, false
	}
	if err != nil {
		t.Fatalf("读状态文件: %v", err)
	}
	var st hintSeenState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("状态文件应合法 JSON: %v（%q）", err, b)
	}
	return st, true
}

// writeHintSeen 直写状态文件（构造损坏/过期/超限夹具用）。
func writeHintSeen(t *testing.T, data string, st hintSeenState) {
	t.Helper()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("夹具序列化: %v", err)
	}
	if err := os.WriteFile(hintSeenPath(filepath.Dir(data)), b, 0o644); err != nil {
		t.Fatalf("写状态夹具: %v", err)
	}
}

func TestHintDedupPerSession(t *testing.T) {
	t.Run("第1/2次发射第3次抑制", func(t *testing.T) {
		data := hintFixture(t)
		// 两次调用各自递增计数（有副作用），须独立判断；staticcheck SA4000 禁 || 同形。
		if !runHint(t, data, dedupPayload("sess-A")) {
			t.Fatal("第 1 次应发射（stdout 非空）")
		}
		if !runHint(t, data, dedupPayload("sess-A")) {
			t.Fatal("第 2 次应发射（stdout 非空）")
		}
		if runHint(t, data, dedupPayload("sess-A")) {
			t.Fatal("第 3 次应抑制（空 stdout）")
		}
		// 抑制不留痕：guard-hits.jsonl 恰 2 行（静默语义）。
		b, err := os.ReadFile(filepath.Join(filepath.Dir(data), "guard-hits.jsonl"))
		if err != nil {
			t.Fatalf("读留痕: %v", err)
		}
		if lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n"); len(lines) != 2 {
			t.Fatalf("抑制后留痕应恰 2 行，得 %d：%q", len(lines), b)
		}
		// 状态：sess-A×H-001 count=2。
		st, ok := readHintSeen(t, data)
		if !ok {
			t.Fatal("发射两次后状态文件应存在")
		}
		e := st.Entries["sess-A"+hintSeenKeySep+h001Key()]
		if e.Count != 2 {
			t.Fatalf("sess-A 计数应 2，得 %d（%v）", e.Count, st.Entries)
		}
	})

	t.Run("不同会话互不影响", func(t *testing.T) {
		data := hintFixture(t)
		if !runHint(t, data, dedupPayload("sess-A")) {
			t.Fatal("sess-A 第 1 次应发射")
		}
		if !runHint(t, data, dedupPayload("sess-A")) {
			t.Fatal("sess-A 第 2 次应发射")
		}
		if !runHint(t, data, dedupPayload("sess-B")) {
			t.Fatal("sess-B 首次发射不应被 sess-A 计数抑制")
		}
	})

	t.Run("无session不去重", func(t *testing.T) {
		data := hintFixture(t)
		// 直跑/无会话标识形态：不去重（宁多勿漏），三连发全发射。
		noSid := `{"tool_name":"Bash","tool_response":"sql: no such column: e.name"}`
		for i := 1; i <= 3; i++ {
			if !runHint(t, data, noSid) {
				t.Fatalf("无 session_id 第 %d 次应照常发射", i)
			}
		}
	})

	t.Run("状态损坏仍发射fail-open", func(t *testing.T) {
		data := hintFixture(t)
		if err := os.WriteFile(hintSeenPath(filepath.Dir(data)), []byte("{broken"), 0o644); err != nil {
			t.Fatalf("写损坏夹具: %v", err)
		}
		if !runHint(t, data, dedupPayload("sess-C")) {
			t.Fatal("状态文件损坏应按未去重照常发射（fail-open）")
		}
		// 写回自愈：损坏内容被合法状态覆盖，含本会话计数。
		st, ok := readHintSeen(t, data)
		if !ok || st.Entries["sess-C"+hintSeenKeySep+h001Key()].Count != 1 {
			t.Fatalf("损坏文件应被写回自愈: ok=%v entries=%v", ok, st.Entries)
		}
	})

	t.Run("7天过期重置", func(t *testing.T) {
		data := hintFixture(t)
		old := time.Now().Add(-8 * 24 * time.Hour).Format(time.RFC3339)
		writeHintSeen(t, data, hintSeenState{Entries: map[string]hintSeenEntry{
			"sess-A" + hintSeenKeySep + h001Key(): {Count: 2, LastSeen: old},
		}})
		// 已达上限但条目过期：按未去重重新发射。
		if !runHint(t, data, dedupPayload("sess-A")) {
			t.Fatal("过期条目应重置计数照常发射")
		}
		st, _ := readHintSeen(t, data)
		e := st.Entries["sess-A"+hintSeenKeySep+h001Key()]
		if e.Count != 1 {
			t.Fatalf("过期重发射后计数应从 1 起算，得 %d（%v）", e.Count, st.Entries)
		}
	})

	t.Run("512上限丢最旧", func(t *testing.T) {
		data := hintFixture(t)
		now := time.Now().Format(time.RFC3339)
		st := hintSeenState{Entries: map[string]hintSeenEntry{}}
		oldestKey := "sess-old" + hintSeenKeySep + "H-001"
		st.Entries[oldestKey] = hintSeenEntry{Count: 1, LastSeen: time.Now().Add(-time.Hour).Format(time.RFC3339)}
		for i := 0; i < 511; i++ {
			st.Entries[fmt.Sprintf("sess-%03d"+hintSeenKeySep+"H-001", i)] = hintSeenEntry{Count: 1, LastSeen: now}
		}
		writeHintSeen(t, data, st) // 512 条满载
		if !runHint(t, data, dedupPayload("sess-new")) {
			t.Fatal("满载状态下新会话首发射应放行")
		}
		after, _ := readHintSeen(t, data)
		if len(after.Entries) != 512 {
			t.Fatalf("超限后应恰 512 条，得 %d", len(after.Entries))
		}
		if _, exists := after.Entries[oldestKey]; exists {
			t.Fatal("超限应丢 last_seen 最旧条目")
		}
		if after.Entries["sess-new"+hintSeenKeySep+h001Key()].Count != 1 {
			t.Fatalf("新条目应已落状态: %v", after.Entries["sess-new"+hintSeenKeySep+h001Key()])
		}
	})

	t.Run("同ID双规则各自计数不互吞", func(t *testing.T) {
		// tester 2026-12-18 F4：同 ID 两条不同规则旧实现共享计数，A 发 2 次
		// 后 B 永静默；去重键含规则指纹后各发 2 次再各自静默。
		data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
		if err := os.MkdirAll(data, 0o755); err != nil {
			t.Fatal(err)
		}
		rf := guard.RulesFile{Version: 1, Hints: []guard.Hint{
			{ID: "H-1", Signature: "alpha-error-aaa", Context: "A 提示", Enabled: true},
			{ID: "H-1", Signature: "beta-error-bbb", Context: "B 提示", Enabled: true},
		}}
		if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
			t.Fatal(err)
		}
		payload := func(text string) string {
			return `{"tool_name":"Bash","tool_response":"` + text + `","cwd":"F:/proj","session_id":"sess-dup"}`
		}
		if !runHint(t, data, payload("alpha-error-aaa")) {
			t.Fatal("A 第 1 次应发射")
		}
		if !runHint(t, data, payload("alpha-error-aaa")) {
			t.Fatal("A 第 2 次应发射")
		}
		if runHint(t, data, payload("alpha-error-aaa")) {
			t.Fatal("A 第 3 次应抑制")
		}
		if !runHint(t, data, payload("beta-error-bbb")) {
			t.Fatal("同 ID 的另一条规则 B 不应被 A 的计数吞掉")
		}
		if !runHint(t, data, payload("beta-error-bbb")) {
			t.Fatal("B 第 2 次应发射")
		}
		if runHint(t, data, payload("beta-error-bbb")) {
			t.Fatal("B 第 3 次应抑制")
		}
	})
}
