// secret_test.go：R-secret 密钥内容防护矩阵——真形态命中/占位符豁免/
// secret 目录豁免（段级精确）/私钥块/Bash 命令面不查/overrides 可关。
// 正例 key 全为假值（形态逼真，非真实凭据）。
package guard

import (
	"strings"
	"testing"
)

func TestSecretContent(t *testing.T) {
	realSK := `api_key = "sk-ab12cd34ef56gh78ij90kl12"`      // sk- 22 位随机形态（含数字）
	placeholder := `api_key = "sk-EXAMPLE-your-key-here"`    // 纯字母+连字符：无数字 → 豁免
	realGHP := `token: "ghp_ab12cd34ef56gh78ij90klmnopqr12"` // ghp_ 30 位随机形态
	realXox := "xox" + "b-1234567890-abcdefghijklmnop"       // Slack 真形态（拼接：避免 GitHub secret-scanning 把测试假值当真实泄漏）
	pemHead := "-----BEGIN RSA PRIVATE KEY-----"             // 私钥块：头即高置信
	cases := []struct {
		name    string
		content string
		path    string
		wantHit bool
	}{
		{"sk- 真形态项目 src/ 命中", realSK, "F:/proj/src/a.go", true},
		{"sk-EXAMPLE 占位符放行", placeholder, "F:/proj/src/a.go", false},
		{"ghp_ 真形态命中", realGHP, "F:/proj/src/b.go", true},
		{"ghp_ 短形态放行", `token: "ghp_short123"`, "F:/proj/src/b.go", false},
		{"AKIA 真形态命中", `aws_id = "AKIAIOSFODNN7EXAMPLE"`, "F:/proj/src/c.go", true},
		{"xox 真形态命中", realXox, "F:/proj/src/d.go", true},
		{"xox 占位符放行", `xoxb-EXAMPLE-token-here`, "F:/proj/src/d.go", false},
		{"私钥块命中", pemHead, "F:/proj/src/key.pem", true},
		{"secret/ 目录豁免", realSK, "F:/proj/secret/key.txt", false},
		{"MSYS 形态 secret/ 豁免", realSK, "/f/proj/secret/key.txt", false},
		{"段级精确：secret-utils 不豁免", realSK, "F:/proj/secret-utils/a.go", true},
		{"空内容不查", "", "F:/proj/src/a.go", false},
		// 2026-12-16 左边界修复：文件名里「…sk-」接长后缀不是密钥（拼接写法，
		// 避免测试源码自身命中旧规则）；真形态在行首、等号后仍须命中。
		{"文件名误报放行：ta 开头长名", "见 " + "ta" + "sk-accep" + "tance-notes-20261216.md", "F:/proj/docs/a.md", false},
		{"文件名误报放行：dis 开头日志", "日志 " + "dis" + "k-cleanup-run-202612" + "16.log", "F:/proj/docs/a.md", false},
		{"行首真形态仍命中", strings.Split(realSK, `"`)[1], "F:/proj/src/a.go", true},
		{"等号后无引号真形态仍命中", "key=" + strings.Split(realSK, `"`)[1], "F:/proj/src/a.go", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := matchSecretContent(tc.content, tc.path)
			if tc.wantHit && h == nil {
				t.Fatalf("应命中：%q @ %s", tc.content, tc.path)
			}
			if !tc.wantHit && h != nil {
				t.Fatalf("不应命中：%q @ %s", tc.content, tc.path)
			}
		})
	}
}

func TestSecretVerdict(t *testing.T) {
	const proj = "F:/proj"
	content := `key := "sk-ab12cd34efgh12345678"`

	// Write 面项目内：R-secret deny（归属判定本会放行，密钥面独拦）。
	v := AnalyzeSession("Write", "", "F:/proj/src/a.go", content, proj, proj, "s1", nil, nil, RulesFile{})
	if v.Decision != DecisionDeny || v.Rule != "R-secret" {
		t.Fatalf("Write 面密钥内容应 R-secret deny，得 %v/%s", v.Decision, v.Rule)
	}
	if !strings.Contains(v.Reason, "secret/") || !strings.Contains(v.Reason, "sk-EXAMPLE") {
		t.Fatalf("deny 文案缺指引：%q", v.Reason)
	}

	// Bash 命令面不查（仅 Write/Edit 落盘动作）。
	if v := AnalyzeSession("Bash", `echo `+content, "", "", proj, proj, "s1", nil, nil, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("Bash 面不应触发 R-secret，得 %v/%s", v.Decision, v.Rule)
	}

	// overrides 关闭：放行。
	rfOff := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{"R-secret": {Enabled: false}}}
	if v := AnalyzeSession("Edit", "", "F:/proj/src/a.go", content, proj, proj, "", nil, nil, rfOff); v.Decision != DecisionAllow {
		t.Fatalf("R-secret 关闭后应放行，得 %v", v.Decision)
	}

	// secret/ 目录豁免：项目内直接放行（内容含 key 形态也不伤密钥目录正常写）。
	if v := AnalyzeSession("Write", "", "F:/proj/secret/key.txt", content, proj, proj, "", nil, nil, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("secret/ 下写密钥应放行，得 %v/%s", v.Decision, v.Reason)
	}
}
