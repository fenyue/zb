// serve_port_warning_test.go：默认口被占降级 MCP-only 的警告文案——如实
// 陈述后果（本实例只提供 MCP，UI/状态条/调度不可用）+按 OS 给排查命令，
// 不再建议「用 --port 指定其他端口后重启」（显式非默认端口实例永不调度、
// 不写端口文件）；bindCause 解包掉 httpapi.listen 包装文案里的同款误导。
package serve

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestPortOccupiedWarning(t *testing.T) {
	cause := errors.New("listen tcp 127.0.0.1:7900: bind: 地址已被占用")
	for _, tc := range []struct{ goos, want, unwanted string }{
		{"windows", "netstat -ano | findstr 7900", "lsof"},
		{"darwin", "lsof -i :7900", "netstat"},
		{"linux", "lsof -i :7900", ""}, // 其余 OS 两条并列
	} {
		got := portOccupiedWarning(tc.goos, cause)
		for _, must := range []string{
			"只提供 MCP", "Web UI", "状态条", "调度", "5s", "端口释放后自动恢复",
			cause.Error(), tc.want,
		} {
			if !strings.Contains(got, must) {
				t.Errorf("goos=%s 文案应含 %q，实得:\n%s", tc.goos, must, got)
			}
		}
		if tc.unwanted != "" && strings.Contains(got, tc.unwanted) {
			t.Errorf("goos=%s 文案不应含他平台命令 %q", tc.goos, tc.unwanted)
		}
		// 旧文案的误导建议不得残留。
		for _, legacy := range []string{"或释放端口", "指定其他端口后重启", "可用 --port 指定其他端口"} {
			if strings.Contains(got, legacy) {
				t.Errorf("goos=%s 文案残留旧建议 %q", tc.goos, legacy)
			}
		}
		for _, line := range strings.Split(strings.TrimRight(got, "\n"), "\n") {
			if !strings.HasPrefix(line, "zb serve 警告: ") {
				t.Errorf("每行应带「zb serve 警告: 」前缀，实得 %q", line)
			}
		}
	}
}

func TestBindCause(t *testing.T) {
	inner := errors.New("bind: boom")
	wrapped := fmt.Errorf("监听 127.0.0.1:7900 失败（端口 7900 被占用？可用 --port 指定其他端口）: %w", inner)
	got := bindCause(wrapped)
	if !errors.Is(got, inner) {
		t.Fatalf("包装错误应解包出成因，得 %v", got)
	}
	if strings.Contains(got.Error(), "--port") {
		t.Fatalf("成因不应带 httpapi 包装文案里的 --port 建议，得 %q", got.Error())
	}
	plain := errors.New("plain boom")
	if bindCause(plain) != plain {
		t.Fatalf("非包装错误应原样返回，得 %v", bindCause(plain))
	}
}
