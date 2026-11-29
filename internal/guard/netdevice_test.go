package guard

import (
	"os"
	"testing"
)

// TestNetDeviceWriteTargets 覆盖 2026-11-24 实测：bash 网络伪设备
// （/dev/tcp、/dev/udp）不是文件系统写入，R-write 不得弹窗；同族未知
// /dev 目标按「没写明白的全拒」升格 deny；真实项目外路径保持 ask。
func TestNetDeviceWriteTargets(t *testing.T) {
	root := t.TempDir()
	temps := []string{os.TempDir()}

	cases := []struct {
		name string
		cmd  string
		want Decision
		rule string
	}{
		{"tcp 探测", `echo > /dev/tcp/192.0.2.10/22`, DecisionAllow, ""},
		{"udp 探测", `echo > /dev/udp/1.2.3.4/53`, DecisionAllow, ""},
		{"bash -c 内层 tcp", `bash -c "echo > /dev/tcp/192.0.2.10/22"`, DecisionAllow, ""},
		{"tcp 带服务名端口", `echo x > /dev/tcp/localhost/ssh`, DecisionAllow, ""},
		{"未知设备目标", `echo hi > /dev/foo`, DecisionDeny, "R-write"},
		{"残缺 tcp 前缀", `echo hi > /dev/tcp`, DecisionDeny, "R-write"},
		{"bash -c 内层未知设备", `bash -c "echo hi > /dev/foo"`, DecisionDeny, "R-write"},
		{"真实项目外路径仍 ask", `echo hi > /e/outside/x`, DecisionAsk, "R-write"},
	}

	for _, c := range cases {
		v := Analyze("Bash", c.cmd, "", root, root, temps, nil, RulesFile{})
		if v.Decision != c.want {
			t.Fatalf("%s: decision=%v want=%v rule=%q paths=%v reason=%q", c.name, v.Decision, c.want, v.Rule, v.Paths, v.Reason)
		}
		if c.rule != "" && v.Rule != c.rule {
			t.Fatalf("%s: rule=%q want=%q", c.name, v.Rule, c.rule)
		}
	}

	// Write/Edit 面同样按不可解析设备路径拒绝（不弹窗）
	if v := Analyze("Write", "", "/dev/foo", root, root, temps, nil, RulesFile{}); v.Decision != DecisionDeny {
		t.Fatalf("Write /dev/foo: decision=%v want=deny", v.Decision)
	}
	// 空设备读/写保持放行（isNullDevice 既有面不回退）
	if v := Analyze("Bash", `echo x > /dev/null`, "", root, root, temps, nil, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("/dev/null 应放行: decision=%v rule=%q", v.Decision, v.Rule)
	}
}
