package ledger

// zb ledger init 建库测试（REQ-021）：幂等建库并打印库路径与项目根。

import (
	"io"
	"os"
	"strings"
	"testing"
)

// captureStdout 临时接管 os.Stdout 捕获 Run 的 fmt.Printf 输出。
func captureStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	rc := fn()
	_ = w.Close()
	os.Stdout = old
	out, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("读取 stdout: %v", err)
	}
	return rc, string(out)
}

func TestLedgerInit(t *testing.T) {
	data := t.TempDir()
	root := t.TempDir()
	wantPath := DBPath(data, root)
	wantRoot := CanonicalRoot(root)

	rc, out := captureStdout(t, func() int {
		return Run([]string{"init", "--project", root, "--data", data})
	})
	if rc != 0 {
		t.Fatalf("ledger init rc=%d 输出=%q", rc, out)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("init 后库文件应存在 %s: %v", wantPath, err)
	}
	if !strings.Contains(out, wantPath) {
		t.Fatalf("输出应含库路径 %q，得 %q", wantPath, out)
	}
	if !strings.Contains(out, wantRoot) {
		t.Fatalf("输出应含项目根 %q，得 %q", wantRoot, out)
	}

	// 写一条数据后重复 init：幂等不破坏既有数据、rc=0。
	st, err := Open(data, root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id, err := st.AddReq("幂等守卫需求", "", "", "", "")
	if err != nil {
		st.Close()
		t.Fatalf("AddReq: %v", err)
	}
	st.Close()

	rc2, out2 := captureStdout(t, func() int {
		return Run([]string{"init", "--project", root, "--data", data})
	})
	if rc2 != 0 {
		t.Fatalf("重复 init rc=%d 输出=%q", rc2, out2)
	}
	if !strings.Contains(out2, wantPath) {
		t.Fatalf("重复 init 输出应含库路径 %q，得 %q", wantPath, out2)
	}
	st2, err := Open(data, root)
	if err != nil {
		t.Fatalf("重复 init 后 Open: %v", err)
	}
	defer st2.Close()
	req, err := st2.GetReq(id)
	if err != nil || req == nil {
		t.Fatalf("重复 init 后既有需求项应保留: id=%s req=%+v err=%v", id, req, err)
	}
}
