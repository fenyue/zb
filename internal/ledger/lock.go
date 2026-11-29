package ledger

// 写互斥锁（guard.lockHostRewrite 同款 O_EXCL 语义，2026-11-16 复制以最小
// 侵入为准——guard 版未导出且语义绑定 host-sessions 降级口径，抽公共反而
// 牵动已验证代码）。不变量：
//   - O_CREATE|O_EXCL 独占创建锁文件；50ms 间隔重试至 timeout；
//   - 锁文件 mtime>10s 视为持锁进程崩溃残留，删后重抢（正常持锁毫秒级，
//     2~4s 等待窗远小于 10s 不误伤活锁）；
//   - Close 失败=锁态不可靠，清场（删锁）并上抛；
//   - 超时返回 ErrLockTimeout——CLI 映射 exit 3，hook 放弃 stderr 一行。

import (
	"os"
	"time"
)

// lockDeadlockTakeover 残留锁接管阈值。
const lockDeadlockTakeover = 10 * time.Second

// acquireLock 抢同目录互斥锁；抢到返回删锁的解锁函数。调用方必须检查
// unlock 非 nil 才可 defer（err 非 nil 时 unlock 恒 nil）。
func acquireLock(lockPath string, timeout time.Duration) (func(), error) {
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			if cerr := f.Close(); cerr != nil {
				os.Remove(lockPath) // Close 败=锁态不可靠：清场后上抛
				return nil, cerr
			}
			return func() { os.Remove(lockPath) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if fi, serr := os.Stat(lockPath); serr == nil && time.Since(fi.ModTime()) > lockDeadlockTakeover {
			os.Remove(lockPath) // 死锁接管：删残留锁立即重抢
			continue
		}
		if time.Now().After(deadline) {
			return nil, ErrLockTimeout
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// withLock 持锁执行 fn（锁范围=整个写事务+备份轮转，读写全程持锁——
// hostsess P1-1 同款教训：锁外读/锁内写混合会竞态）。
func withLock(lockPath string, timeout time.Duration, fn func() error) error {
	unlock, err := acquireLock(lockPath, timeout)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}
