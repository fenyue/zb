// listen.go：端口绑定（v5 起固定默认 7900，禁探测漂移）与端口/token 文件写入。
package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
)

// DefaultPort 是生产固定端口：测试实例占坑后生产端口漂移曾导致 zb.port
// 指向错误实例（v5 用户反馈 #3），故默认精确绑定本端口、被占即失败，
// 只有显式 --port 才能改。
const DefaultPort = 7900

const tokenFileName = "zb.token"

// Start 按 wanted 端口起 listener（仅 127.0.0.1）：>0 精确绑定（被占失败）；
// 0=内核分配临时端口（仅供测试，禁止生产依赖——端口每次不同）。
// 成功后写端口文件（内容 "<host>:<port>"，同目录 tmp+rename 原子写）与
// 同目录 token 文件（32 hex；已存在且合法则复用，见 ensureTokenFile——leader
// 更换后已打开页面的写接口不 401）。portFile 空串=跳过两文件写入
// （自测隔离：显式非默认端口/临时端口实例绝不注册发现文件，D2 教训）。
// 调用方负责 Close；端口文件不随退出删除——多实例共用同一文件时，先退出
// 者删文件会破坏后启动实例的注册信息。
func Start(host string, wanted int, portFile string) (net.Listener, error) {
	ln, err := listen(host, wanted)
	if err != nil {
		return nil, err
	}
	port, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		ln.Close()
		return nil, fmt.Errorf("listener 地址 %v 非 TCP", ln.Addr())
	}
	if portFile == "" {
		return ln, nil
	}
	content := host + ":" + strconv.Itoa(port.Port)
	if err := writePortFile(portFile, content); err != nil {
		ln.Close()
		return nil, err
	}
	// token：已存在且合法则复用（leader 更换不轮换），缺失/损坏才原子写新的。
	if err := ensureTokenFile(TokenPath(portFile)); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// TokenPath 返回 portFile 同目录下 token 文件路径（T6：serve 把它交给
// httpapi 供写接口校验与 /kb 页注入）。
func TokenPath(portFile string) string {
	return filepath.Join(filepath.Dir(portFile), tokenFileName)
}

func listen(host string, wanted int) (net.Listener, error) {
	if wanted == 0 {
		// ":0" = 内核分配临时端口：端口不固定，仅供测试并行起多实例。
		ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return nil, fmt.Errorf("监听 %s 临时端口: %w", host, err)
		}
		return ln, nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(wanted)))
	if err != nil {
		return nil, fmt.Errorf("监听 %s:%d 失败（端口 %d 被占用？可用 --port 指定其他端口）: %w",
			host, wanted, wanted, err)
	}
	return ln, nil
}

// writePortFile 原子写（O11）：同目录临时文件写全量后 rename 覆盖——
// 读端（install/ui 等）永远看到完整内容，不会读到 O_TRUNC 截断后的
// 半截端口。Windows 下 Go 的 os.Rename 内部走 MoveFileEx(REPLACE_EXISTING)
// 可直接覆盖已存在文件；若实测失败需改「先删后 rename」并注明。
func writePortFile(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建端口文件目录: %w", err)
	}
	// CreateTemp 0o600 且文件名不撞（同目录保证与目标同一卷，rename 原子）。
	tmp, err := os.CreateTemp(dir, ".zb.port-*")
	if err != nil {
		return fmt.Errorf("创建端口临时文件: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			os.Remove(tmpName) // 成功路径 rename 后已改名，此处仅清失败残留
		}
	}()
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return fmt.Errorf("写端口临时文件 %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭端口临时文件 %s: %w", tmpName, err)
	}
	// 端口是公开本机信息，保持与直写等价的 0o644（CreateTemp 出厂 0o600）。
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("收紧端口临时文件权限 %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("原子替换端口文件 %s: %w", path, err)
	}
	tmpName = "" // rename 成功：目标路径即最终内容，无残留可清
	return nil
}

// ensureTokenFile 保证 path 处有合法 token（C6，2026-11-26）：文件已存在且
// 内容合法→原样复用——leader 更换（某 ZCode 会话的 serve 退出、另一个接管
// 默认端口）后 token 不轮换，已打开的后台页面写接口不会集体 401；缺失/读
// 不了/内容损坏或非法→重新生成并原子写。「合法」=生成规则本身（见 isToken；
// 空文件不合法——空 token 在 loadToken 恒 fail-closed，绝不能被复用）。
func ensureTokenFile(path string) error {
	if b, err := os.ReadFile(path); err == nil && isToken(trimASCIISpace(b)) {
		// 复用也保持 0o600：历史 0o644 文件此前靠每次启动重写时收紧，复用
		// 后不再重写，须在此显式收紧（Windows 权限位无效但无害）。
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("收紧 token 文件权限: %w", err)
		}
		return nil
	}
	return writeTokenFile(path)
}

// isToken 报告 b 是否为合法 token：生成规则本身（writeTokenFile：16 字节
// crypto/rand → 32 位小写 hex），不含任何空白。
func isToken(b []byte) bool {
	if len(b) != 32 {
		return false
	}
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// trimASCIISpace 去首尾 ASCII 空白。token 字符集不含空白，只需容忍编辑器
// 补的尾换行/缩进（loadToken 比对前同样 TrimSpace），无需 Unicode 语义。
func trimASCIISpace(b []byte) []byte {
	for len(b) > 0 && isASCIISpace(b[0]) {
		b = b[1:]
	}
	for len(b) > 0 && isASCIISpace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	return b
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// tokenTempWrite 是「向临时文件写 token 全量内容」步（包级 seam 仅供测试
// 注入写中途失败、断言不留半截文件；生产恒为直写）。
var tokenTempWrite = func(f *os.File, tok string) error {
	_, err := f.WriteString(tok)
	return err
}

// writeTokenFile 在指定路径写一枚新 zb.token（16 字节 crypto/rand → 32 hex）。
// 原子写（同 writePortFile）：同目录临时文件写全量后 rename 覆盖——读端
// （写接口鉴权、zb ui 注入）永远看到完整 token，读不到 O_TRUNC 截断后的
// 半截；任一步失败临时文件即清，目标文件保持原样。Windows 下 os.Rename 走
// MoveFileEx(REPLACE_EXISTING)，见 writePortFile 注释。
// 0o600：写接口凭据仅属主可读（POSIX 端生效；Windows 由 ACL 继承，权限位
// 不起作用但无害）。
func writeTokenFile(path string) error {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Errorf("生成 token: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建 token 目录: %w", err)
	}
	// CreateTemp 0o600 且文件名不撞（同目录=与目标同卷，rename 原子）。
	tmp, err := os.CreateTemp(dir, ".zb.token-*")
	if err != nil {
		return fmt.Errorf("创建 token 临时文件: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			os.Remove(tmpName) // 成功路径 rename 后已改名，此处仅清失败残留
		}
	}()
	if err := tokenTempWrite(tmp, hex.EncodeToString(b[:])); err != nil {
		tmp.Close()
		return fmt.Errorf("写 token 临时文件 %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭 token 临时文件 %s: %w", tmpName, err)
	}
	// CreateTemp 出厂即 0o600；显式收紧保留原契约——rename 整体替换旧文件，
	// 目标恒 0600（历史 0o644 的损坏文件被替换后随之收敛）。
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("收紧 token 临时文件权限 %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("原子替换 token 文件 %s: %w", path, err)
	}
	tmpName = "" // rename 成功：目标路径即最终内容，无残留可清
	return nil
}
