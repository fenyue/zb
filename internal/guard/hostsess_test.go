// 宿主会话事件留痕测试（2026-11-16，宿主子会话围栏待遇）：append→load 往返、
// 写前 30 天惰性清理（整文件重写+临时文件不残留）、IsHostSubsession 命中/
// 不中/文件缺失 fail-open、LoadHostEvents 缺失空+nil。
package guard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustAppend(t *testing.T, root, event, sid, extra string) {
	t.Helper()
	if err := AppendHostEvent(root, event, sid, extra); err != nil {
		t.Fatalf("AppendHostEvent(%s,%s): %v", event, sid, err)
	}
}

// TestHostSessionsAppendLoadRoundTrip append→load 往返：行数/顺序/字段一致。
func TestHostSessionsAppendLoadRoundTrip(t *testing.T) {
	root := t.TempDir()
	mustAppend(t, root, "create", "sess_aaaa1111aaaa", "编码任务")
	mustAppend(t, root, "rename", "sess_aaaa1111aaaa", "子代理coder：编码任务")
	mustAppend(t, root, "create", "sess_bbbb2222bbbb", "另一个")
	evs, err := LoadHostEvents(root)
	if err != nil {
		t.Fatalf("LoadHostEvents: %v", err)
	}
	if len(evs) != 3 {
		t.Fatalf("期望 3 行，得 %d：%+v", len(evs), evs)
	}
	if evs[0].Event != "create" || evs[0].SessionID != "sess_aaaa1111aaaa" || evs[0].Extra != "编码任务" {
		t.Fatalf("行 0 字段不符：%+v", evs[0])
	}
	if evs[1].Event != "rename" || evs[1].Extra != "子代理coder：编码任务" {
		t.Fatalf("行 1 字段不符：%+v", evs[1])
	}
	if evs[2].SessionID != "sess_bbbb2222bbbb" {
		t.Fatalf("行 2 字段不符：%+v", evs[2])
	}
	if evs[0].Ts.After(evs[2].Ts) {
		t.Fatalf("ts 应随追加递增：%+v", evs)
	}
}

// TestHostSessionsAppendPrunesStale 写前清理：>30 天 ts 行在 append 时被丢弃
// 并整文件重写（原子：.tmp 不残留），窗内行与新行保留（29 天边界内保留）。
func TestHostSessionsAppendPrunesStale(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, hostSessionsFile)
	rows := []HostEvent{
		{Ts: time.Now().Add(-31 * 24 * time.Hour), Event: "create", SessionID: "sess_old0000old0", Extra: "x"},
		{Ts: time.Now().Add(-29 * 24 * time.Hour), Event: "create", SessionID: "sess_edge29d01ed", Extra: "edge"},
		{Ts: time.Now().Add(-time.Hour), Event: "create", SessionID: "sess_keep1111kee", Extra: "y"},
	}
	var raw []byte
	for _, e := range rows {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, append(b, '\n')...)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, root, "rename", "sess_keep1111kee", "子代理tester：t")
	evs, err := LoadHostEvents(root)
	if err != nil {
		t.Fatalf("LoadHostEvents: %v", err)
	}
	if len(evs) != 3 {
		t.Fatalf("超龄行应被清理（31 天弃/29 天留+新行=3），得 %d：%+v", len(evs), evs)
	}
	for _, e := range evs {
		if e.SessionID == "sess_old0000old0" {
			t.Fatalf("31 天前行应被丢弃：%+v", evs)
		}
	}
	// 重写临时文件已改 os.CreateTemp 唯一名（并发安全），按前缀 glob 断言无残留。
	if m, _ := filepath.Glob(filepath.Join(root, hostSessionsFile+".tmp*")); len(m) != 0 {
		t.Fatalf("重写后不应残留临时文件：%v", m)
	}
}

// TestIsHostSubsession 命中/不中/fail-open：create 行命中、异 sid 不中、
// 仅 rename 行不构成宿主子会话、文件缺失与空参恒 false。
func TestIsHostSubsession(t *testing.T) {
	root := t.TempDir()
	mustAppend(t, root, "create", "sess_host1111host", "p")
	mustAppend(t, root, "rename", "sess_host1111host", "子代理coder：p")
	if !IsHostSubsession(root, "sess_host1111host") {
		t.Fatal("create 行命中应判宿主子会话")
	}
	if IsHostSubsession(root, "sess_other0000othe") {
		t.Fatal("未命中 sid 应判非宿主")
	}
	root2 := t.TempDir()
	mustAppend(t, root2, "rename", "sess_only1rename", "子代理tester：x")
	if IsHostSubsession(root2, "sess_only1rename") {
		t.Fatal("仅 rename 行不应判宿主子会话")
	}
	if IsHostSubsession(t.TempDir(), "sess_host1111host") {
		t.Fatal("文件缺失应 fail-open 判非宿主")
	}
	if IsHostSubsession("", "sess_host1111host") || IsHostSubsession(root, "") {
		t.Fatal("空 dataRoot/空 sid 应 fail-open 判非宿主")
	}
}

// TestLoadHostEventsMissing 文件缺失=空切片+nil（调用方按 len==0 打印无记录）；
// 空 dataRoot 上抛错误；坏行跳过不炸。
func TestLoadHostEventsMissing(t *testing.T) {
	evs, err := LoadHostEvents(t.TempDir())
	if err != nil || len(evs) != 0 {
		t.Fatalf("文件缺失应空+nil：%+v %v", evs, err)
	}
	if _, err := LoadHostEvents(""); err == nil {
		t.Fatal("空 dataRoot 应上抛错误")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, hostSessionsFile), []byte("not-json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if evs, err := LoadHostEvents(root); err != nil || len(evs) != 0 {
		t.Fatalf("坏行应跳过：%+v %v", evs, err)
	}
}

// TestAppendHostEventConcurrentRewrite 并发重写不丢行（2026-11-16 审计 P1-1
// 回归）：预置 31 天超龄行迫使全部并发走重写路径，N 个 goroutine（模拟多进
// 程）同读旧快照竞争 O_EXCL 锁重写/超时降级追加，断言全部 create 行存活。
// 修复前各进程写同名固定 .tmp+rename 互抹，24 进程并发实测 3 轮全灭（期望
// 24 行实得 1 行）。
func TestAppendHostEventConcurrentRewrite(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, hostSessionsFile)
	stale, _ := time.Now().Add(-31 * 24 * time.Hour).MarshalText()
	pre := `{"ts":"` + string(stale) + `","event":"create","session_id":"sess_old0000old0","extra":"x"}`
	if err := os.WriteFile(path, []byte(pre+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const N = 24
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := AppendHostEvent(root, "create", fmt.Sprintf("sess_rw%08d", i), "p"); err != nil {
				t.Errorf("并发 append #%d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	evs, err := LoadHostEvents(root)
	if err != nil {
		t.Fatalf("LoadHostEvents: %v", err)
	}
	got := 0
	for _, e := range evs {
		if e.Event == "create" && strings.HasPrefix(e.SessionID, "sess_rw") {
			got++
		}
	}
	if got != N {
		t.Fatalf("并发重写丢行：期望 %d 条 create 全存活，实得 %d（文件共 %d 行）", N, got, len(evs))
	}
	// 正常完成后锁文件应已解锁删除（超时降级者不产锁文件）。
	if _, err := os.Stat(filepath.Join(root, hostSessionsFile+".lock")); !os.IsNotExist(err) {
		t.Fatalf("锁文件应已解锁删除：%v", err)
	}
}

// TestLockHostRewriteStaleTakeover 死锁接管路径（审计 P1-1 单测）：预置
// 11s 前的残留锁文件（>10s TTL），重写路径应删残留锁照常完成而非 2s 空等
// 后降级——事件落盘且锁文件被正常解锁删除。
func TestLockHostRewriteStaleTakeover(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, hostSessionsFile)
	stale, _ := time.Now().Add(-31 * 24 * time.Hour).MarshalText()
	if err := os.WriteFile(path, []byte(`{"ts":"`+string(stale)+`","event":"create","session_id":"sess_old0000old0","extra":"x"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(root, hostSessionsFile+".lock")
	if err := os.WriteFile(lock, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-11 * time.Second)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, root, "create", "sess_takeover01ta", "接管")
	evs, err := LoadHostEvents(root)
	if err != nil {
		t.Fatalf("LoadHostEvents: %v", err)
	}
	found := false
	for _, e := range evs {
		if e.SessionID == "sess_takeover01ta" {
			found = true
		}
	}
	if !found {
		t.Fatalf("残留锁应被接管、事件应落盘：%+v", evs)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("接管后锁文件应被正常解锁删除：%v", err)
	}
}
