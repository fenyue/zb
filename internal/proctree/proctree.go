// Package proctree 统一管理子进程树的配置、归属、整树击杀与释放。
//
// 背景（2026-12-16 实测）：Windows 上 Git Bash（MSYS）起的子进程，其
// Windows 父进程指向一个已退出的中转进程，taskkill /T 按父快照遍历找不到
// 它们，只杀最外层进程；残留孤儿握着输出管道会拖满调用方的宽限。Job
// Object 让后代由内核自动归属，TerminateJobObject 一次整树击杀，不依赖
// 父链快照。
//
// 调用契约（平台实现见 proctree_windows.go / proctree_unix.go）：
//
//	Configure(c) → c.Start() → Attach(c)（nil=平台无此机制或失败，调用方
//	走兜底）→ Kill(c)（超时/取消时整树击杀）→ Close()（释放；Windows 关
//	job 句柄顺带结束 job 内仍存活的后代）。
package proctree
