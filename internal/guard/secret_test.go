// secret_test.go：R-secret 密钥内容防护矩阵——真形态命中/占位符豁免/
// secret 目录豁免（段级精确）/私钥块/Bash 命令面不查/overrides 可关。
// 正例 key 全为假值（形态逼真，非真实凭据）。
package guard

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSecretContent(t *testing.T) {
	realSK := `api_key = "sk-ab12cd34ef56gh78ij90kl12"`                  // sk- 22 位随机形态（含数字）
	placeholder := `api_key = "sk-EXAMPLE-your-key-here"`                // 纯字母+连字符：无数字 → 豁免
	realGHPat := "git" + "hub_pat_" + "Ab12cd34Ef56Gh78Ij90Kl12Mn34Op56" // 形态逼真假值（拼接：避开 secret-scanning）
	realGHP := `token: "ghp_ab12cd34ef56gh78ij90klmnopqr12"`             // ghp_ 30 位随机形态
	realGHO := "gh" + "o_" + "ab12cd34ef56gh78ij90klmnopqr12"            // gho_ 30 位随机形态（拼接避开 secret-scanning）
	realXox := "xox" + "b-1234567890-abcdefghijklmnop"                   // Slack 真形态（拼接：避免 GitHub secret-scanning 把测试假值当真实泄漏）
	pemHead := "-----BEGIN RSA PRIVATE KEY-----"                         // 私钥块：头即高置信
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
		// 2026-12-17 github_pat_ 左边界对齐（同 sk-/ghp_/gho_ 口径）：紧贴
		// 字母/数字的前缀不是密钥；行首真形态仍命中。
		{"github_pat_ 真形态命中", realGHPat, "F:/proj/src/e.go", true},
		{"github_pat_ 紧贴字母放行", "见 my" + realGHPat, "F:/proj/docs/b.md", false},
		{"github_pat_ 紧贴数字放行", "x1" + realGHPat, "F:/proj/docs/b.md", false},
		// M1 ⑧：gho_ 左边界负例补档（紧贴字母/数字不命中，真形态仍命中）。
		{"gho_ 真形态命中", realGHO, "F:/proj/src/f.go", true},
		{"gho_ 紧贴字母放行", "见 my" + realGHO, "F:/proj/docs/c.md", false},
		{"gho_ 紧贴数字放行", "x9" + realGHO, "F:/proj/docs/c.md", false},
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

// 首匹配遮蔽修复回归（2026-12-17 评审缺陷 3）：同内容里「无数字占位符在前
// + 同前缀真密钥在后」旧口径 FindString 首匹配占位符即整条规则 continue，
// 后位真密钥漏拦；改 FindAllString 逐匹配甄别后任一过甄别即命中。
func TestSecretContentFirstMatchShadowing(t *testing.T) {
	placeholder := "sk-EXAMPLE-your-key-here" // 纯字母+连字符：无数字
	realSK := "sk-" + "ab12cd34ef56gh78ij90kl12"
	if h := matchSecretContent(placeholder+"\n"+realSK, "F:/proj/src/a.go"); h == nil {
		t.Fatalf("占位符在前、真密钥在后应命中：%q", placeholder+"\n"+realSK)
	}
	if h := matchSecretContent(realSK+"\n"+placeholder, "F:/proj/src/a.go"); h == nil {
		t.Fatalf("真密钥在前、占位符在后应命中（顺序无关）")
	}
	if h := matchSecretContent(placeholder, "F:/proj/src/a.go"); h != nil {
		t.Fatalf("纯占位符仍应放行：%q", placeholder)
	}
}

// FindSecretHits（opensync 复用）与围栏原判定等价性：若干运行时拼接样本上
// 「导出函数有无命中」必须与 matchSecretContent 的原判定一致；同时校验
// 命中区间合法与左边界前缀已剥离。密钥形态串一律运行时拼接，不落字面量。
func TestFindSecretHitsEquivalence(t *testing.T) {
	sk := "sk-" + "ab12cd34ef56gh78ij90kl12"
	ghp := "ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5"
	gho := "gho_" + "Ab12Cd34Ef56Gh78Ij90Kl12Mn34Op56"
	ghpat := "git" + "hub_pat_" + "Ab12Cd34Ef56Gh78Ij90Kl12Mn34Op56"
	akia := "AK" + "IA" + "IOSFODNN7EXAMPLE"
	xox := "xo" + "xb-1234567890-abcdefghijklmnop"
	pem := "-----BEGIN " + "RSA PRIVATE KEY-----"
	placeholder := "sk-" + "EXAMPLE-your-key-here"
	samples := []struct {
		name    string
		text    string
		wantHit bool
	}{
		{"空串", "", false},
		{"普通文本", "hello world", false},
		{"sk 真形态（行首）", sk, true},
		{"sk 真形态（等号边界）", "key=" + sk, true},
		{"sk 占位符无数字", "key=" + placeholder, false},
		{"sk 紧贴字母非密钥", "ta" + sk, false},
		{"ghp 真形态", "token=" + ghp, true},
		{"ghp 紧贴数字非密钥", "x1" + ghp, false},
		{"ghp 短形态", "ghp_short123", false},
		{"gho 真形态", "oauth " + gho, true},
		{"github_pat 真形态", "pat " + ghpat, true},
		{"github_pat 紧贴字母非密钥", "my" + ghpat, false},
		{"AKIA 真形态", akia, true},
		{"xox 真形态", xox, true},
		{"私钥块", pem, true},
		{"占位符在前真密钥在后", placeholder + "\n" + sk, true},
	}
	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			hits := FindSecretHits(tc.text)
			verdict := matchSecretContent(tc.text, "F:/proj/src/a.go") != nil
			if (len(hits) > 0) != verdict {
				t.Fatalf("导出函数有无命中=%v 与围栏判定=%v 不一致：%q", len(hits) > 0, verdict, tc.text)
			}
			if (len(hits) > 0) != tc.wantHit {
				t.Fatalf("命中预期=%v，实际=%d 条：%q", tc.wantHit, len(hits), tc.text)
			}
			for _, h := range hits {
				if h.Start < 0 || h.End > len(tc.text) || h.Start >= h.End {
					t.Fatalf("命中区间非法 [%d,%d) len=%d", h.Start, h.End, len(tc.text))
				}
				if h.Rule == "" {
					t.Fatalf("命中规则名为空：%+v", h)
				}
				sub := tc.text[h.Start:h.End]
				switch h.Rule {
				case "sk-key":
					if !strings.HasPrefix(sub, "sk-") {
						t.Fatalf("sk 命中区间未剥左边界：%q", sub)
					}
				case "ghp-token":
					if !strings.HasPrefix(sub, "ghp_") {
						t.Fatalf("ghp 命中区间未剥左边界：%q", sub)
					}
				case "gho-token":
					if !strings.HasPrefix(sub, "gho_") {
						t.Fatalf("gho 命中区间未剥左边界：%q", sub)
					}
				case "github-pat":
					if !strings.HasPrefix(sub, "github_pat_") {
						t.Fatalf("github_pat 命中区间未剥左边界：%q", sub)
					}
				}
			}
		})
	}
}

// TestFindSecretHitRanges 锁定命中区间切出的子串恰好等于密钥本身：密钥
// 紧贴中文等全角字符时，左边界必须按 UTF-8 字符宽度剥离，不能只加 1 字节
// 切进多字节字符中间。
func TestFindSecretHitRanges(t *testing.T) {
	sk := "sk-" + "ab12cd34ef56gh78ij90kl12"
	ghp := "ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5"
	gho := "gho_" + "Ab12Cd34Ef56Gh78Ij90Kl12Mn34Op56"
	ghpat := "git" + "hub_pat_" + "Ab12Cd34Ef56Gh78Ij90Kl12Mn34Op56"
	placeholder := "sk-" + "EXAMPLE-your-key-here"
	samples := []struct {
		name    string
		text    string
		wantKey string
	}{
		{"行首 sk", sk, sk},
		{"等号后 sk", "key=" + sk, sk},
		{"全角冒号后 sk", "密钥：" + sk, sk},
		{"中文紧贴 sk", "中文" + sk, sk},
		{"中文紧贴 ghp", "令牌" + ghp, ghp},
		{"全角逗号后 gho", "，" + gho, gho},
		{"中文紧贴 github_pat", "见" + ghpat, ghpat},
		{"占位符在前真密钥在后", placeholder + " 后 " + sk, sk},
	}
	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			hits := FindSecretHits(tc.text)
			if len(hits) != 1 {
				t.Fatalf("应恰有 1 条命中，得 %d：%+v", len(hits), hits)
			}
			h := hits[0]
			if h.Start < 0 || h.End > len(tc.text) || h.Start >= h.End {
				t.Fatalf("命中区间非法 [%d,%d) len=%d", h.Start, h.End, len(tc.text))
			}
			if !utf8.RuneStart(tc.text[h.Start]) || (h.End < len(tc.text) && !utf8.RuneStart(tc.text[h.End])) {
				t.Fatalf("命中区间切在多字节字符中间：[%d,%d) text=%q", h.Start, h.End, tc.text)
			}
			sub := tc.text[h.Start:h.End]
			if !utf8.ValidString(sub) {
				t.Fatalf("命中子串不是合法 UTF-8：%q", sub)
			}
			if sub != tc.wantKey {
				t.Fatalf("命中子串应恰好等于密钥 %q，得 %q（区间 [%d,%d)）", tc.wantKey, sub, h.Start, h.End)
			}
			wantStart := strings.LastIndex(tc.text, tc.wantKey)
			if h.Start != wantStart || h.End != wantStart+len(tc.wantKey) {
				t.Fatalf("命中区间应精确覆盖密钥 [%d,%d)，得 [%d,%d)",
					wantStart, wantStart+len(tc.wantKey), h.Start, h.End)
			}
		})
	}
}
