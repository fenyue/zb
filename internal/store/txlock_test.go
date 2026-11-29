package store

// txlock_test.go：写连接事务锁模式（C4，2026-11-26）。
//
// 背景：DEFERRED 事务「先读后写」时，若期间另一连接已提交写入，本事务的读
// 快照即陈旧——SQLite 对陈旧快照的写锁升级直接返回 SQLITE_BUSY_SNAPSHOT
// （517）且不调用 busy handler（重试不可能成功），DSN 里的 busy_timeout 因此
// 形同虚设（scout 实测 583µs 即返回）。修法=写连接 DSN 带 _txlock=immediate：
// BEGIN IMMEDIATE 即取写锁，锁被他持有时受 busy_timeout 等待；进入事务后的
// 读恒基于最新已提交快照，不存在陈旧快照升级。
//
// 两用例都直接走生产 dsn()——被测对象就是这条 DSN，不另拼连接串。

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// txLockFixture 按连接串 d 建单表临时库并插入一行 a。
func txLockFixture(t *testing.T, d string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", d)
	if err != nil {
		t.Fatalf("open %q: %v", d, err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(`CREATE TABLE entry(id INTEGER PRIMARY KEY, entry_id TEXT UNIQUE, v TEXT)`); err != nil {
		t.Fatalf("建表: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO entry(entry_id, v) VALUES('a','0')`); err != nil {
		t.Fatalf("插入: %v", err)
	}
	return db
}

// txLockInterleave 复刻「并发写者持写锁期间，另一事务开事务→先读→后写」的
// 交错：
//
//	B 开事务并写（未提交，持写锁）→ A 开事务（计 Begin 耗时）→ A 读
//	→ 150ms 后 B 提交 → A 写 → A 提交
//
// 返回 A 的 Begin 耗时与 A 写/提交的错误。
//   - DEFERRED（对照=修复前）：A 的 Begin 立即返回；B 提交后 A 的读快照陈旧，
//     A 的写必得 SQLITE_BUSY_SNAPSHOT。
//   - IMMEDIATE（生产）：A 的 Begin 阻塞到 B 提交才返回（受 busy_timeout 等待），
//     之后读到的是含 B 写入的最新快照，写与提交均成功。
func txLockInterleave(t *testing.T, db *sql.DB) (beginWait time.Duration, err error) {
	t.Helper()
	ctx := context.Background()
	connA, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("取连接 A: %v", err)
	}
	defer connA.Close()
	connB, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("取连接 B: %v", err)
	}
	defer connB.Close()
	txB, err := connB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("B 开事务: %v", err)
	}
	defer txB.Rollback() // noop：Commit 后回滚是空操作
	if _, err := txB.Exec(`UPDATE entry SET v='1' WHERE entry_id='a'`); err != nil {
		t.Fatalf("B 写: %v", err)
	}
	committed := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		committed <- txB.Commit()
	}()
	// TxOptions 缺省=非 ReadOnly：锁模式由 DSN 的 _txlock 决定（同 db.Begin()）。
	t0 := time.Now()
	txA, err := connA.BeginTx(ctx, nil)
	beginWait = time.Since(t0)
	if err != nil {
		<-committed
		return beginWait, fmt.Errorf("A 开事务: %w", err)
	}
	defer txA.Rollback() // noop：Commit 后回滚是空操作
	var n int
	if err := txA.QueryRow(`SELECT COUNT(*) FROM entry WHERE entry_id='a'`).Scan(&n); err != nil {
		<-committed
		return beginWait, fmt.Errorf("A 先读: %w", err)
	}
	writeT0 := time.Now()
	_, werr := txA.Exec(`UPDATE entry SET v='2' WHERE entry_id='a'`)
	writeWait := time.Since(writeT0) // 写步耗时进错误串：对照分支据此可读出「是否等了 busy_timeout」
	if werr != nil {
		<-committed
		return beginWait, fmt.Errorf("A 后写（耗时 %s）: %w", writeWait, werr)
	}
	cerr := txA.Commit()
	if berr := <-committed; berr != nil {
		t.Fatalf("B 提交: %v", berr)
	}
	return beginWait, cerr
}

// TestWriteTxLockImmediate 锁两件事：生产 DSN 带 _txlock=immediate（且 WAL/
// busy_timeout 未被顺手改掉）；同一交错下生产 DSN 的「先读后写」成功，而
// 去掉 _txlock=immediate 的对照 DSN（=修复前）失败——对照证明这个交错确实
// 碰得到写锁，生产分支的成功不是侥幸。
func TestWriteTxLockImmediate(t *testing.T) {
	prod := dsn(filepath.Join(t.TempDir(), "prod.db"))
	for _, must := range []string{"_txlock=immediate", "_pragma=journal_mode(WAL)", "_pragma=busy_timeout(2000)"} {
		if !strings.Contains(prod, must) {
			t.Fatalf("写连接 DSN 应含 %s: %q", must, prod)
		}
	}

	beginWait, err := txLockInterleave(t, txLockFixture(t, prod))
	if err != nil {
		t.Fatalf("IMMEDIATE：并发写者持锁期间开事务应等待后成功，got err=%v（Begin 耗时 %s）", err, beginWait)
	}
	// B 持锁 150ms 才提交：A 的 Begin 只有阻塞到那一刻才可能返回——这即
	// 「Begin 即取写锁、受 busy_timeout 等待」的持锁等待语义证据。
	if beginWait < 100*time.Millisecond {
		t.Fatalf("IMMEDIATE：Begin 应阻塞到并发写者提交（≥100ms），实际 %s——未在 Begin 取写锁", beginWait)
	}

	// 对照库用另一个文件（同文件二次建表会撞已存在的 entry 表）。
	defFull := dsn(filepath.Join(t.TempDir(), "deferred.db"))
	deferred := strings.Replace(defFull, "&_txlock=immediate", "", 1)
	if deferred == defFull {
		t.Fatalf("对照 DSN 替换失败（生产 DSN 已不含 _txlock=immediate？）: %q", defFull)
	}
	beginWait, err = txLockInterleave(t, txLockFixture(t, deferred))
	if err == nil {
		t.Fatalf("DEFERRED 对照应失败（陈旧快照的写锁升级=SQLITE_BUSY_SNAPSHOT），却成功了（Begin 耗时 %s）", beginWait)
	}
	if !strings.Contains(err.Error(), "locked") && !strings.Contains(err.Error(), "517") {
		t.Fatalf("DEFERRED 对照的失败应为 SQLITE_BUSY 类，got: %v", err)
	}
	t.Logf("对照（DEFERRED，=修复前）: Begin 耗时 %s，写/提交错误: %v", beginWait, err)
}

// TestStoreConcurrentWritersAllSucceed 是真实写路径的并发闸：每轮两个
// goroutine 同时 PutEntry 同一条目（事务内先 locate 读、后 UPDATE——正是
// DEFERRED 下撞 BUSY_SNAPSHOT 的形态），第三个 goroutine AddEntry 新条目；
// 全部成功、无 locked，且末态自洽（条目正文=最后一轮某写者的值）。
// 修复前（DEFERRED）同款并发每轮都有写者失败，见 2026-11-26 修复记录。
func TestStoreConcurrentWritersAllSucceed(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	const rounds, writers = 20, 3
	base := Payload{Kind: KindLesson, Shard: "zcode", Ref: "1", Title: "并发写", Body: "b0"}
	op, entryID, err := s.PutEntry(base)
	if err != nil || op != OpAdd {
		t.Fatalf("预置条目: op=%q err=%v", op, err)
	}

	var mu sync.Mutex
	var errs []error
	for r := 0; r < rounds; r++ {
		start := make(chan struct{})
		var round sync.WaitGroup
		for w := 0; w < writers; w++ {
			round.Add(1)
			go func(w, r int) {
				defer round.Done()
				<-start // 同一轮各写者同时起跑，最大化读快照重叠
				p := base
				var werr error
				if w < 2 {
					p.Body = fmt.Sprintf("w%d-r%d", w, r)
					_, _, werr = s.PutEntry(p)
				} else {
					p.Ref = strconv.Itoa(r + 2)
					p.Body = fmt.Sprintf("add-r%d", r)
					_, werr = s.AddEntry(p)
				}
				if werr != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("写者%d 第%d轮: %w", w, r, werr))
					mu.Unlock()
				}
			}(w, r)
		}
		close(start)
		round.Wait()
	}
	if len(errs) > 0 {
		t.Fatalf("%d/%d 次写失败（首条: %v）", len(errs), rounds*writers, errs[0])
	}
	// 末态自洽：条目正文=最后一轮两名写者之一的值（content 与 index 一致）。
	body, ok, err := s.GetBody(entryID)
	if err != nil || !ok {
		t.Fatalf("读回条目正文: ok=%v err=%v", ok, err)
	}
	last := fmt.Sprintf("w0-r%d", rounds-1)
	alt := fmt.Sprintf("w1-r%d", rounds-1)
	if body != last && body != alt {
		t.Fatalf("末态正文 %q 应为最后一轮某写者的值（%q 或 %q）", body, last, alt)
	}
}
