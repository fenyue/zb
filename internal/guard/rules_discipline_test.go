// rules_discipline_test.go：执行纪律强制化三规则（R-shell-cmd-msys /
// R-shell-write-src / R-sed-in-place-src，2026-11-16，
// task/2026-11-16-zb-执行纪律强制化.md）正反例锁定。
// 排除面四陷阱（10813 条回测定案）全部有放行反例：引号包裹反斜杠能跑 /
// rg·grep 模式串内文本 / heredoc 喂 stdin / tmp 探针（token 或 cd 链生效
// cwd 豁免）；>> 追加与 2>&1 合并放行；既有面（R-sed/R-redirect-src）
// 命中 ID 不变由组序保证（关既有规则后锁本组专属命中）。

package guard

import (
	"strings"
	"testing"
)

// R-shell-cmd-msys 四形态：无引号反斜杠=拦 / 引号包裹=放 / 正斜杠=放 /
// 无反斜杠=放；另锁 cmd.exe+/c、&& 切段后 cmd 段、无 c 旗标、模式串文本。
func TestShellCmdMsysRule(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{}
	denies := []string{
		`cmd //c scripts\build.cmd`,            // 裸反斜杠载荷（回测实证失败形态）
		`cmd.exe /c tools\gen.exe --out x`,     // cmd.exe + /c 形态
		`cd F:\proj && cmd //c scripts\go.cmd`, // && 切段后 cmd 段命中
	}
	for _, cmd := range denies {
		v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf)
		if v.Decision != DecisionDeny || v.Rule != "R-shell-cmd-msys" {
			t.Fatalf("%q 应 R-shell-cmd-msys deny，得 %+v", cmd, v)
		}
		if !strings.Contains(v.Reason, "run_exec") {
			t.Fatalf("%q deny 文案应指路 run_exec：%q", cmd, v.Reason)
		}
	}
	allows := []string{
		`cmd //c "scripts\build.cmd"`, // 引号包裹反斜杠：回测实证能跑
		`cmd //c scripts/build.cmd`,   // 正斜杠形态
		`cmd //c build.cmd`,           // 无反斜杠
		`cmd //k scripts\x.cmd`,       // 无 //c /c 旗标
		`rg -n 'cmd //c a\b' x.go`,    // 模式串文本：引号词单 token 不中 cmd
		`echo cmd //c "a\b"`,          // 载荷引号包裹
	}
	for _, cmd := range allows {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
			t.Fatalf("%q 应放行，得 %+v", cmd, v)
		}
	}
	// cmd 内建（del/rd）的路径操作数是既有矩阵合法形态：不撞本规则，
	// 归 R-del/R-write 面（回测定案的载荷收窄口径锁定）。
	for _, cmd := range []string{
		`cmd //c del /q E:\outside\x`,
		`cmd /c rd /s /q F:\proj\tmp`,
		`cmd //c rd C:\Users\u\.zcode`,
	} {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf); v.Rule == "R-shell-cmd-msys" {
			t.Fatalf("cmd 内建路径操作数不应命中 R-shell-cmd-msys：%q → %+v", cmd, v)
		}
	}
}

// R-shell-write-src 四形态：>src=拦 / >tmp=放 / >>=放 / 模式串=放；另锁
// fd 合并、heredoc 喂 stdin、cd tmp 生效目录豁免。R-redirect-src 关闭后
// 锁本规则专属命中（.cc/.tsx/.mjs 在其集外）。
func TestShellWriteSrcRule(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{
		"R-redirect-src": {Enabled: false},
	}}
	denies := []string{
		`echo x > src.cc`,                  // 附着目标（cc 在 R-redirect-src 集外）
		`cat in.txt > gen.tsx`,             // 独立 > token 目标
		`go vet ./... 2>&1 > lint.cxx`,     // fd 合并不吞后续真重定向
		`python gen.py > internal/out.mjs`, // 相对子目录
	}
	for _, cmd := range denies {
		v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf)
		if v.Decision != DecisionDeny || v.Rule != "R-shell-write-src" {
			t.Fatalf("%q 应 R-shell-write-src deny，得 %+v", cmd, v)
		}
		if !strings.Contains(v.Reason, "Edit") {
			t.Fatalf("%q deny 文案应指路 Edit：%q", cmd, v.Reason)
		}
	}
	allows := []string{
		`echo x > tmp/probe.py`,                                // tmp 段豁免（绝对/相对统一口径）
		`cat in.txt > sub/tmp/probe.rs`,                        // 非首段 tmp 同豁免
		`cd tmp && cat d > gen.py`,                             // cd 链生效目录在 tmp：探针豁免
		`echo x >> trace.mjs`,                                  // >> 追加排除面
		`grep "a > b" log.txt`,                                 // 模式串双引号 > 目标非源码后缀
		`make all 2>&1 | tee out.log`,                          // fd 合并+管道
		`python - <<EOF`,                                       // heredoc 喂 stdin：无文件目标
		`echo 'x > y.go'`,                                      // 单引号字面 >（redirLive=false）
		`go build > /c/Users/u/AppData/Local/Temp/out.go 2>&1`, // TEMP 豁免区走 R-write 豁免语义
	}
	for _, cmd := range allows {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
			t.Fatalf("%q 应放行，得 %+v", cmd, v)
		}
	}
	// 项目外源码目标归 R-write ask 面（既有矩阵锁定语义，本规则不越面）。
	if v := Analyze("Bash", `echo x > /e/main.go`, "", cwd, root, temps, protects, rf); v.Decision == DecisionDeny && v.Rule == "R-shell-write-src" {
		t.Fatalf("项目外源码目标不应命中 R-shell-write-src：%+v", v)
	}
	// 既有面共存：R-redirect-src 在役时 .go 目标仍由其先命中（组序不变）。
	rfLive := RulesFile{}
	if v := Analyze("Bash", `echo x > app.go`, "", cwd, root, temps, protects, rfLive); v.Decision != DecisionDeny || v.Rule != "R-redirect-src" {
		t.Fatalf("R-redirect-src 在役应保持先命中，得 %+v", v)
	}
}

// R-sed-in-place-src 四形态：sed -i src=拦 / rg 搜"sed -i"=放 / sed 无
// -i=放 / tmp 目标=放。R-sed 关闭后锁本规则专属命中与 Edit 指路；在役时
// R-sed 先命中（兜底链）。
func TestSedInPlaceSrcRule(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{
		"R-sed": {Enabled: false},
	}}
	denies := []string{
		`sed -i s/a/b/ src.py`,
		`sed -i.bak 's/foo/bar/' internal/a.go`, // -iSUFFIX 附着形态
		`sed --in-place s/x/y/ main.rs`,         // --in-place 长旗标
		`PYTHONUTF8=1 sed -i s/a/b/ b.ts`,       // env 赋值前导
	}
	for _, cmd := range denies {
		v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf)
		if v.Decision != DecisionDeny || v.Rule != "R-sed-in-place-src" {
			t.Fatalf("%q 应 R-sed-in-place-src deny，得 %+v", cmd, v)
		}
		if !strings.Contains(v.Reason, "Edit") {
			t.Fatalf("%q deny 文案应指路 Edit：%q", cmd, v.Reason)
		}
	}
	allows := []string{
		`rg -n "sed -i" x.go`,        // 模式串陷阱：段首动词 rg
		`sed s/a/b/ src.py`,          // 无 -i：只读流编辑
		`sed -i s/a/b/ tmp/probe.py`, // tmp 目标豁免
		`sed -n 1p file.txt`,         // 无 -i 无源码目标
		`grep -n "sed --in-place" a.md`,
	}
	for _, cmd := range allows {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
			t.Fatalf("%q 应放行，得 %+v", cmd, v)
		}
	}
	// 既有面共存：R-sed 在役时 sed -i 仍 deny（R-sed 先命中）。
	rfLive := RulesFile{}
	if v := Analyze("Bash", `sed -i s/a/b/ src.py`, "", cwd, root, temps, protects, rfLive); v.Decision != DecisionDeny || v.Rule != "R-sed" {
		t.Fatalf("R-sed 在役应保持先命中，得 %+v", v)
	}
	// overrides 对新规则同样生效：三规则全关后放行。
	rfOff := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{
		"R-shell-cmd-msys":   {Enabled: false},
		"R-shell-write-src":  {Enabled: false},
		"R-sed-in-place-src": {Enabled: false},
		"R-sed":              {Enabled: false},
		"R-redirect-src":     {Enabled: false},
	}}
	for _, cmd := range []string{`cmd //c scripts\x.cmd`, `echo x > src.cc`, `sed -i s/a/b/ src.py`} {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rfOff); v.Decision != DecisionAllow {
			t.Fatalf("三规则全关后 %q 应放行，得 %+v", cmd, v)
		}
	}
}

// bareBackslashTokens / cmdMsysPayload 单元级正反例（R-shell-cmd-msys 的
// 引号感知与载荷收窄核心）。
func TestBareBackslashToken(t *testing.T) {
	hits := map[string][]string{
		`cmd //c scripts\build.cmd`: {`scripts\build.cmd`},
		`cmd /c a\b c\d`:            {`a\b`, `c\d`},
		`F:\x && cmd //c y\z`:       {`F:\x`, `y\z`},
	}
	for s, want := range hits {
		got := bareBackslashTokens(s)
		if len(got) != len(want) {
			t.Fatalf("bareBackslashTokens(%q)=%q，want %q", s, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("bareBackslashTokens(%q)[%d]=%q，want %q", s, i, got[i], want[i])
			}
		}
	}
	nohits := []string{
		`cmd //c "scripts\build.cmd"`, // 引号包裹
		`cmd //c 'a\b'`,               // 单引号包裹
		`cmd //c scripts/build.cmd`,   // 无反斜杠
		`"a b"\x cmd`,                 // 混合形态 fail-open（词含引号段放行）
	}
	for _, s := range nohits {
		if got := bareBackslashTokens(s); len(got) != 0 {
			t.Fatalf("bareBackslashTokens(%q)=%q，应空", s, got)
		}
	}
	if !cmdMsysPayload(`Scripts\Build.CMD`) || !cmdMsysPayload(`tools\gen.exe`) || !cmdMsysPayload(`a.bat`) {
		t.Fatal("载荷形态（.cmd/.bat/.exe 尾缀，大小写不敏感）应命中")
	}
	for _, w := range []string{`F:\proj\tmp`, `E:\outside\x`, `C:\Users\u\.zcode`, `scripts\build`} {
		if cmdMsysPayload(w) {
			t.Fatalf("非载荷词 %q 不应命中", w)
		}
	}
}

// pathHasTmpSeg / cwdInTmp 单元级口径锁定。
func TestDisciplineTmpScope(t *testing.T) {
	for _, p := range []string{"tmp/x.py", "a/tmp/b.go", "/tmp/x", "f:/proj/tmp/y.go"} {
		if !pathHasTmpSeg(cleanLower(p)) {
			t.Fatalf("pathHasTmpSeg(%q) 应 true", p)
		}
	}
	for _, p := range []string{"tmpdir/x.py", "src/tmputil.go", "f:/proj/x.py"} {
		if pathHasTmpSeg(cleanLower(p)) {
			t.Fatalf("pathHasTmpSeg(%q) 应 false（段级精确，非子串）", p)
		}
	}
	if !cwdInTmp(cleanLower("f:/proj/tmp")) || cwdInTmp(cleanLower("f:/proj")) {
		t.Fatal("cwdInTmp 口径不符")
	}
}
