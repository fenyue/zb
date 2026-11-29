package ledger

// item_id 追溯测试（M2 工程规范 4，验收 8）：FirstItemID 正反例表+
// RecordCommit 落库 item_id 往返。假根零真实环境（newTestStore）。

import (
	"testing"
	"time"
)

// TestFirstID 三用例+边界：含记号/小写不误填/多记号取首个/无记号/粘连。
func TestFirstItemID(t *testing.T) {
	cases := []struct{ name, subject, want string }{
		{"含 REQ 记号", "REQ-001 修复xx", "REQ-001"},
		{"小写前缀不误填", "fix bug（bug-002 小写）", ""},
		{"多记号取首个", "BUG-002 修复登录，另见 REQ-003", "BUG-002"},
		{"无记号", "chore: 日常提交", ""},
		{"前缀粘连不命中", "XREQ-001 粘连", ""},
	}
	for _, c := range cases {
		if got := FirstItemID(c.subject); got != c.want {
			t.Fatalf("%s: FirstItemID(%q)=%q，期望 %q", c.name, c.subject, got, c.want)
		}
	}
}

// TestRecordCommitItemID 落库往返：含记号行 item_id=REQ-042，无记号行空串。
func TestRecordCommitItemID(t *testing.T) {
	st, _, _ := newTestStore(t)
	const shaMark = "abcd1234ffff00001111222233334444"
	const shaPlain = "eeee1234ffff00001111222233334444"
	if err := st.RecordCommit(shaMark, time.Now().Unix(), "REQ-042 追溯往返", "sess-tr", nil); err != nil {
		t.Fatalf("RecordCommit: %v", err)
	}
	if err := st.RecordCommit(shaPlain, time.Now().Unix(), "无记号提交", "sess-tr", nil); err != nil {
		t.Fatalf("RecordCommit: %v", err)
	}
	evs, err := st.Events(0, "")
	if err != nil {
		t.Fatal(err)
	}
	byRef := map[string]string{}
	for _, e := range evs {
		if e.Kind == "commit" {
			byRef[e.Ref] = e.ItemID
		}
	}
	if byRef[shaMark] != "REQ-042" {
		t.Fatalf("item_id 应为 REQ-042，实得 %q", byRef[shaMark])
	}
	if byRef[shaPlain] != "" {
		t.Fatalf("无记号 item_id 应空串，实得 %q", byRef[shaPlain])
	}
}
