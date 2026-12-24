package steer

// 用户点自动登记测试（task/2026-12-24-追踪自动化触发.md）：UserPromptSubmit
// 自动把用户消息落到项目台账库 trace_intakes；寒暄不登记；fail-open。

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
)

func TestSteerIntake(t *testing.T) {
	data := t.TempDir()
	repo := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	st.Close()
	old := traceDataDir
	traceDataDir = func() string { return data }
	t.Cleanup(func() { traceDataDir = old })

	// 非寒暄登记；寒暄不登记
	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: repo, Prompt: "把用户的新要求自动登记到需求表"})
	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: repo, Prompt: "好的"})

	// UserPromptSubmit 分支端到端（带 cwd）：再登记一条
	stdin := fmt.Sprintf(`{"session_id":"s2","hook_event_name":"UserPromptSubmit","prompt":"第二条要求也要自动登记","cwd":%q}`, repo)
	var out, errb bytes.Buffer
	rc := process(strings.NewReader(stdin), &out, &errb,
		filepath.Join(t.TempDir(), "none.sqlite"), filepath.Join(t.TempDir(), "state.json"),
		filepath.Join(t.TempDir(), "nohome"), false)
	if rc != 0 {
		t.Fatalf("UserPromptSubmit rc=%d stderr=%s", rc, errb.String())
	}

	st2, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatalf("ledger.Open 2: %v", err)
	}
	defer st2.Close()
	list, err := st2.ListIntakes("open", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应登记 2 条用户点（寒暄跳过），得 %d: %+v", len(list), list)
	}
}
