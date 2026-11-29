//go:build !windows

package guard

// finalPathByHandle 非 Windows 实现：filepath.EvalSymlinks（Unix 符号链接
// 语义正确，无 junction 概念）。Windows 侧见 writethrough_windows.go。

import (
	"path/filepath"
)

func finalPathByHandle(p string) (string, bool) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	return real, true
}
