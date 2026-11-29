// remind_atomic_test.go：RemindAllow 并发串行化+原子写+剪枝（审计 P3-2
// 2026-11-24）与 escapeDSNPath 百分号转义（P3-5）。零真实环境（TempDir）。
package ledger

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemindAllowConcurrentSingleSession(t *testing.T) {
	dataDir := t.TempDir()
	now := time.UnixMilli(1_700_000_000_000)
	const n = 16
	var wg sync.WaitGroup
	var allowed atomic.Int64
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if RemindAllow(dataDir, "sess-a", now) {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	// 同会话同刻并发：窗口/次数节流下恰 1 次 true；文件经原子写恒完整 JSON。
	if allowed.Load() != 1 {
		t.Fatalf("同会话并发应恰 1 次放行，得 %d", allowed.Load())
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "ledger-remind.json"))
	if err != nil {
		t.Fatalf("read remind state: %v", err)
	}
	var st remindState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("并发写后文件必须为完整 JSON（原子写防撕）: %v", err)
	}
	if len(st.Sessions) != 1 || st.Sessions["sess-a"].Count != 1 {
		t.Fatalf("sessions 应恰 1 条 count=1，got %+v", st.Sessions)
	}
}

func TestRemindSessionsPruned(t *testing.T) {
	dataDir := t.TempDir()
	base := time.UnixMilli(1_700_000_000_000)
	// 超上限的互异会话逐次放行（每会话首调恒 true），触发剪枝。
	for i := 0; i < remindMaxSessions+50; i++ {
		if !RemindAllow(dataDir, "sess-"+string(rune('A'+i%26))+"-"+itoaPad(i), base.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("新会话首调应放行（i=%d）", i)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "ledger-remind.json"))
	if err != nil {
		t.Fatalf("read remind state: %v", err)
	}
	var st remindState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(st.Sessions) != remindMaxSessions {
		t.Fatalf("剪枝后应恰 %d 条，得 %d", remindMaxSessions, len(st.Sessions))
	}
}

// itoaPad 测试用会话唯一化（免引 strconv 依赖噪声）。
func itoaPad(i int) string {
	s := ""
	for i > 0 {
		s = string(rune('0'+i%10)) + s
		i /= 10
	}
	for len(s) < 4 {
		s = "0" + s
	}
	return s
}

func TestEscapeDSNPathPercent(t *testing.T) {
	if got := escapeDSNPath("a%b.db"); got != "a%25b.db" {
		t.Fatalf("路径中的 %% 必须转义为 %%25（审计 P3-5），got %q", got)
	}
}
