//go:build windows

package guard

// finalPathByHandle Windows 实现：os.Open 句柄（syscall.Open 恒带
// FILE_FLAG_BACKUP_SEMANTICS，目录句柄可开）+ GetFinalPathNameByHandleW
// ——唯一能同时解析 junction（reparse point）与符号链接的机制，2026-11-26
// 探针实证（EvalSymlinks 对 junction 返回字面自身）。返回路径剥 `\\?\`
// 前缀（`\\?\UNC\server\share` 还原 `\\server\share`，stripWinLongPrefix
// 与判定面同构）；失败（权限/句柄/DLL）ok=false，调用方 fail-open 字面
// 判定，禁升格 deny。

import (
	"os"
	"syscall"
	"unsafe"
)

var procGetFinalPathNameByHandleW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFinalPathNameByHandleW")

func finalPathByHandle(p string) (string, bool) {
	f, err := os.Open(p)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := make([]uint16, 1024)
	r1, _, _ := procGetFinalPathNameByHandleW.Call(uintptr(f.Fd()), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
	if r1 == 0 || r1 > uintptr(len(buf)) {
		return "", false
	}
	return stripWinLongPrefix(syscall.UTF16ToString(buf[:r1])), true
}
