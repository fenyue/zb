package sessionexport

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// browserCandidates 本机常见 Edge/Chrome 可执行文件候选（按优先级；纯
// 路径拼装不做存在性检查——过滤在 findBrowserFrom，便于单测拼装断言）。
func browserCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		return []string{
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		}
	case "darwin":
		return []string{
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		}
	default:
		return nil
	}
}

// findBrowserFrom 依序探测候选返回首个存在者；全缺报含指引的错误
// （文案含「未找到 Edge/Chrome」与「--browser」，单测断言）。
func findBrowserFrom(candidates []string) (string, error) {
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("未找到 Edge/Chrome，可用 --browser 指定浏览器路径（PDF 导出依赖本机 Edge 或 Chrome 的无头打印）")
}

// findBrowser 自动探测本机浏览器。
func findBrowser() (string, error) { return findBrowserFrom(browserCandidates()) }

// fileURLFor 本地绝对路径 → file:// URL。手写转换（禁花活）：反斜杠归一
// 正斜杠、Windows 盘符小写补三斜杠；URL 元字符转义（analyze.RoDSN 同款
// 口径加 %：#/? 截断 URL、裸 % 会被误读为编码开头）；中文等多字节原样
// 传递（无头浏览器按 UTF-8 解析 file URL）。仅接受绝对路径，调用方保证。
func fileURLFor(p string) string {
	p = filepath.ToSlash(p)
	p = strings.NewReplacer(" ", "%20", "%", "%25", "?", "%3F", "#", "%23").Replace(p)
	if runtime.GOOS == "windows" && len(p) >= 2 && p[1] == ':' {
		p = strings.ToLower(p[:1]) + p[1:]
		return "file:///" + p
	}
	return "file://" + p
}

// pdfTimeout 单次无头打印硬顶：浏览器挂起时 CLI 不许无限等。
const pdfTimeout = 60 * time.Second

// PrintPDF 用本机 Edge/Chrome 无头模式把 html 打印为 PDF。临时 html 与
// 产物同目录（<out>.tmp.html，用后即删）；先清历史残留产物防轮询误判；
// 子进程 CommandContext 60s 硬顶（超时 Kill，Run 内部仍 Wait 收尸，临时
// html 的 defer 清理在 Run 返回后照常执行）；独立 user-data-dir（Puppeteer
// 同款）：复用用户正开的浏览器会因 ProcessSingleton 把命令行移交既有实例
// 后立即退出，打印静默不发生；个别版本成功仍非零退出→产物已落地则放行；
// 产物轮询 ≤20s（150ms 间隔）存在且 >0 字节才认成功，超时报错不挂死。
// browser 空=自动探测（探测不到报含 --browser 指引的错误）。
func PrintPDF(htmlDoc, outPDF, browser string) error {
	if browser == "" {
		var err error
		if browser, err = findBrowser(); err != nil {
			return err
		}
	}
	absOut, err := filepath.Abs(outPDF)
	if err != nil {
		return err
	}
	if err := os.Remove(absOut); err != nil && !os.IsNotExist(err) {
		return err
	}
	tmpHTML := absOut + ".tmp.html"
	if err := os.WriteFile(tmpHTML, []byte(htmlDoc), 0o644); err != nil {
		return err
	}
	defer os.Remove(tmpHTML)

	profileDir, err := os.MkdirTemp("", "zb-export-pdf-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(profileDir)

	ctx, cancel := context.WithTimeout(context.Background(), pdfTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, browser,
		"--headless", "--disable-gpu", "--no-pdf-header-footer",
		"--user-data-dir="+profileDir,
		"--print-to-pdf="+absOut, fileURLFor(tmpHTML))
	if err := cmd.Run(); err != nil {
		if fi, statErr := os.Stat(absOut); statErr != nil || fi.Size() == 0 {
			return fmt.Errorf("浏览器无头打印失败（%s）: %w", filepath.Base(browser), err)
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if fi, err := os.Stat(absOut); err == nil && fi.Size() > 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("PDF 产物 20s 内未生成: %s（浏览器 %s）", absOut, filepath.Base(browser))
		}
		time.Sleep(150 * time.Millisecond)
	}
}
