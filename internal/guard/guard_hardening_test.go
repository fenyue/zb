// guard_hardening_test —— M1（2026-12-18）围栏待修清单清零的锁定测试：
// ② ${X:-..} 默认值裸 ..；③ 花括号分支分隔符剥除+连续分隔符；④ 空变量/
// 粘连拼点族（..$Y、.$Y.、$X..$Y）；⑥ \$ 转义与单引号字面量误报修复。
// 判定断言全部走 Analyze 全流程（allow/ask/deny + 规则名），漏判面（锚定
// 前缀 allowed 才 consult tailHasDotDot）用 $TMP/ 锚定前缀构造；tailHasDotDot
// 单元表补反斜杠分隔符形态（此前零覆盖）。
package guard

import (
	"runtime"
	"testing"
)

func TestGuardHardeningTodoList(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		tool     string
		command  string
		filePath string
		want     Decision
		wantRule string
	}{
		// —— ② ${X:-..} 默认值裸 ..（全形态锁定）——
		{"裸 ${X:-..} 首段变量 deny 不变", "Bash", `rm -rf ${X:-..}`, "", DecisionDeny, "R-del"},
		{"裸 ${X:-../..} 首段变量 deny 不变", "Bash", `rm -rf ${X:-../..}`, "", DecisionDeny, "R-del"},
		{"锚定 ${X:-..} 单点修后 ask", "Bash", `echo x > $TMP/${X:-..}`, "", DecisionAsk, "R-write"},
		{"锚定 ${X:-../..} 两级修后 ask", "Bash", `echo x > $TMP/${X:-../..}`, "", DecisionAsk, "R-write"},
		{"锚定 ${X:-..}/y 带尾段修后 ask", "Bash", `echo x > $TMP/${X:-..}/y`, "", DecisionAsk, "R-write"},
		{"${X:-ok} 正常默认值放行", "Bash", `echo x > $TMP/${X:-ok}`, "", DecisionAllow, "R-write"},
		{"${X:-ok}/y 正常默认值带尾段放行", "Bash", `echo x > $TMP/${X:-ok}/y`, "", DecisionAllow, "R-write"},
		// —— ③ 花括号分隔符剥除 + 连续分隔符 ——
		{"${X}/$Y../y 花括号后分隔符 ask", "Bash", `echo x > $TMP/${X}/$Y../y`, "", DecisionAsk, "R-write"},
		{"$X//$Y../y 连续分隔符 ask", "Bash", `echo x > $TMP/$X//$Y../y`, "", DecisionAsk, "R-write"},
		{"$X//${Y}../y 连续分隔符+花括号 ask", "Bash", `echo x > $TMP/$X//${Y}../y`, "", DecisionAsk, "R-write"},
		{"$X/$Y../y 单斜杠既有 ask 回归", "Bash", `echo x > $TMP/$X/$Y../y`, "", DecisionAsk, "R-write"},
		// —— ④ 空变量/粘连拼点族 ——
		{"$X/..$Y 前缀粘连 ask", "Bash", `echo x > $TMP/$X/..$Y`, "", DecisionAsk, "R-write"},
		{"$X..$Y 中缀粘连 ask", "Bash", `echo x > $TMP/$X..$Y`, "", DecisionAsk, "R-write"},
		{".$Y./z 夹点 ask", "Bash", `echo x > $TMP/.$Y./z`, "", DecisionAsk, "R-write"},
		{"$EMPTY../y 既有口径回归", "Bash", `echo x > $TMP/$EMPTY../y`, "", DecisionAsk, "R-write"},
		{"$X..y 接字面非向上一级放行", "Bash", `echo x > $TMP/$X..y`, "", DecisionAllow, "R-write"},
		{"$X.log 常规扩展名放行", "Bash", `echo x > $TMP/out_$X.log`, "", DecisionAllow, "R-write"},
		// —— ⑥ \$ 转义与单引号字面量误报 ——
		{"rm 字面转义 $ 相对路径放行", "Bash", `rm -rf \$X/y`, "", DecisionAllow, ""},
		{"echo 重定向字面转义 $ 放行", "Bash", `echo hi > \$X/y`, "", DecisionAllow, ""},
		{"rm 单引号字面 $ 放行", "Bash", `rm -rf '$X/y'`, "", DecisionAllow, ""},
		{"rm 转义 $HOME 维持保守 ask", "Bash", `rm -rf \$HOME/x`, "", DecisionAsk, "R-del"},
		{"裸 $X/y 仍首段变量 deny（不放宽）", "Bash", `rm -rf $X/y`, "", DecisionDeny, "R-del"},
		{"裸 $HOME/x 仍 home 判外 ask", "Bash", `rm -rf $HOME/x`, "", DecisionAsk, "R-del"},
		// —— 锚定+变量正常态回归（防 segEscapes 收紧误伤）——
		{"锚定中缀变量目录放行回归", "Bash", `echo x > $TMP/$X/y.log`, "", DecisionAllow, "R-write"},
		{"锚定尾缀变量文件名放行回归", "Bash", `echo x > $TMP/obs_$f.txt`, "", DecisionAllow, "R-write"},
		{"锚定+变量+字面 .. 既有 ask 回归", "Bash", `echo x > $TMP/$X/../y`, "", DecisionAsk, "R-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, tc.command, tc.filePath, cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want || v.Rule != tc.wantRule {
				t.Fatalf("得 %v/%s（paths=%v reason=%q），want %v/%s",
					v.Decision, v.Rule, v.Paths, v.Reason, tc.want, tc.wantRule)
			}
		})
	}
}

// TestGuardHardeningTailDotDot tailHasDotDot 单元表：②③④⑥ 全部正反例 +
// 反斜杠分隔符形态（此前零覆盖）。lit 非 $TMP/ 形态的用例仅为单元表覆盖，
// 漏判面可达性由 TestGuardHardeningTodoList 的锚定前缀用例保证。
func TestGuardHardeningTailDotDot(t *testing.T) {
	cases := []struct {
		name string
		lit  string
		tail string
		want bool
	}{
		{"裸 ..", "$TMP/", "..", true},
		{"正斜杠字面 ..", "$TMP/", "$X/../y", true},
		{"反斜杠字面 ..", "$X/", `..\y`, true},
		{"反斜杠混连分隔", "$X/", `$Y\..\z`, true},
		{"反斜杠连续分隔", "$X/", `$Y\\..\z`, true},
		{"${X:-..} 剥 :- 操作符", "$TMP/", `${X:-..}`, true},
		{"${X-..} 单横杠", "$TMP/", `${X-..}`, true},
		{"${X=..} 等号", "$TMP/", `${X=..}`, true},
		{"${X?..} 问号", "$TMP/", `${X?..}`, true},
		{"${X:+..} 替代值", "$TMP/", `${X:+..}`, true},
		{"${X:-ok} 正常默认值", "$TMP/", `${X:-ok}`, false},
		{"花括号体分隔符不切段", "$TMP/", `${X:-../..}`, true},
		{"连续分隔符", "$TMP/", `$X//$Y../y`, true},
		{"花括号+分隔符连缀", "$TMP/", `${X}/$Y../y`, true},
		{"前缀粘连 ..$Y", "$TMP/", `$X/..$Y`, true},
		{"后缀粘连 $X..$Y", "$TMP/", `$X..$Y`, true},
		{"夹点段内", "$TMP/", `.$Y.`, true},
		{"夹点 leadDot（锚定尾点）", "$TMP/.", `$Y./z`, true},
		{"段中夹点不判", "$TMP/", `a.$Y.c`, false},
		{"接字面不成向上一级", "$TMP/", `$X..y`, false},
		{"常规扩展名", "$TMP/", `$X.log`, false},
		{"普通变量目录", "$TMP/", `$X/y`, false},
		{"普通锚定尾段", "$TMP/", `$ts/build.log`, false},
		{"转义字面 $ 无点不误判", "$TMP/", `\$X/y`, false},
		{"转义字面 $ 后跟字面 .. 仍判", "$TMP/", `\$X/../y`, true},
		{"不闭合 ${ 按字面", "$TMP/", `${X..`, false},
		{"空 tail", "$TMP/", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tailHasDotDot(tc.lit, tc.tail); got != tc.want {
				t.Fatalf("tailHasDotDot(%q, %q) = %v, want %v", tc.lit, tc.tail, got, tc.want)
			}
		})
	}
}

// TestGuardAbsPathTightening M1 ⑨：URL 尾/裸词/C:\Program 截断形态不命中；
// 真实盘符路径/MSYS 盘符路径/POSIX 系统目录（darwin）命中。收紧面=windows
// （POSIX 支只认 MSYS 盘符挂载+截断剔除）；darwin 维持原 POSIX 提取逻辑，
// 逐例按平台断言。winWant/darwinWant=是否应提取出至少一个字面量。
func TestGuardAbsPathTightening(t *testing.T) {
	win := runtime.GOOS == "windows"
	cases := []struct {
		name       string
		code       string
		winWant    bool
		darwinWant bool
	}{
		{"URL 尾斜杠片段不命中", `x = "https://example.com/api/users"`, false, false},
		{"URL 尾不冒充盘符", `x = "https://example.com/f/C:\repo\a"`, false, false},
		{"裸词相对多段不命中", `p = "sub/dir/x"`, false, false},
		// 评审 2026-12-18 收窄：引号包裹的带空格路径=完整字面量，照常命中；
		// 裸词截断（审计 65% 误报主体）继续剔除。
		{"C-Program 引号包裹空格路径命中", `p = 'C:\Program Files\App\x'`, true, true},
		{"C-Program 裸词截断不命中保持", `p = C:\Program Files\App\x`, false, true},
		{"POSIX 非挂载片段 win 不命中", `p = "/home/u/x"`, false, true},
		{"真实盘符路径命中", `p = 'C:\tools\app.exe'`, true, true},
		{"盘符后接操作符仍命中", `p = 'C:\x' && echo done`, true, true},
		{"MSYS 盘符挂载命中", `p = "/f/repo/x"`, true, true},
		{"UNC 命中", `p = r"\\srv\share\x"`, true, true},
		// 修 5 B1：正斜杠 UNC/命名空间形态照常命中（tester 本机落盘实证漏判面）。
		// 主机段用文档保留段 192.0.2.x（TEST-NET-1），避免真实内网地址字面量过开源脱敏词表。
		{"正斜杠 UNC 命中", `p = "//192.0.2.10/share/x"`, true, true},
		{"命名空间 //./ 命中", `p = "//./F:/x"`, true, true},
		{"命名空间 //?/ 命中", `p = "//?/C:/x"`, true, true},
		// 修 6 B2：file:// 不剥除，其路径部分照常命中（windows 经盘符支命中；
		// darwin 原 POSIX 邻接过滤跳过=原逻辑）。
		{"file:// 路径不剥除命中", `p = "curl -T x file:///F:/outside/copy.txt"`, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := absPathsIn(tc.code)
			want := tc.winWant
			if !win {
				want = tc.darwinWant
			}
			if want && len(got) == 0 {
				t.Fatalf("应命中绝对路径字面量：%q → %v", tc.code, got)
			}
			if !want && len(got) != 0 {
				t.Fatalf("不应命中：%q → %v", tc.code, got)
			}
		})
	}
	// darwin POSIX 系统目录命中（原逻辑保留）。
	if !win {
		if got := absPathsIn(`p = "/usr/local/bin/x"`); len(got) != 1 || got[0] != "/usr/local/bin/x" {
			t.Fatalf("darwin POSIX 系统目录应命中：%v", got)
		}
	}
	// 端到端：引号包裹的带空格路径恢复命中（评审收窄，windows 按现行
	// R-inline-write deny）；裸词截断仍放行（保持面）。
	root, cwd, temps, protects := guardEnv(t)
	e2e := []struct {
		name string
		lang string
		code string
		want Decision
	}{
		{"引号包裹带空格路径仍 deny", "python", `subprocess.run(['C:\Program Files\App\x.exe'])`, DecisionDeny},
		{"裸词截断仍放行（评审保持面）", "shell", `rm C:\Program Files\App\x`, DecisionAllow},
		{"真实盘符写仍 deny", "python", `open('C:\tools\data.txt','w').write('x')`, DecisionDeny},
		{"URL 载荷放行", "python", `subprocess.run(['curl','https://example.com/api/users'])`, DecisionAllow},
		// 修 5 B1：正斜杠命名空间形态本机落盘实证漏判面，恢复命中。
		{"命名空间 //./ 写仍 deny", "python", `open('//./F:/outside/x','w').write('x')`, DecisionDeny},
		// 修 6 B2：file:// 本机拷贝原语写目标恢复命中。
		{"file:// 写原语仍 deny", "python", `open('file:///F:/outside/copy.txt','w').write('x')`, DecisionDeny},
	}
	for _, tc := range e2e {
		t.Run("e2e/"+tc.name, func(t *testing.T) {
			v := AnalyzeOpaqueScript(tc.lang, tc.code, cwd, root, "s1", temps, protects, RulesFile{})
			if win && v.Decision != tc.want {
				t.Fatalf("得 %v/%s（%q），want %v", v.Decision, v.Rule, tc.code, tc.want)
			}
		})
	}
}

// TestGuardRB1RB2EscDollarFace 修复轮 3：转义字面化语义收窄。RB1——\$
// 字面化只属于 Bash 命令面，Write/Edit 路径值面（nodePath）前导 `\$` 恢复
// 盘根相对/变量头判定（reviewer 实证 file_path="\$Recycle.Bin\x" 曾误
// allow）；RB2——PS 包裹形态的 `\$` 不字面化（PS 自行展开，reviewer 实证
// 双引号/单引号两形态均一行可达），恢复 varhead deny。
func TestGuardRB1RB2EscDollarFace(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		tool     string
		command  string
		filePath string
		want     Decision
		wantRule string
	}{
		// RB1：路径值面前导 \$ 恢复盘根相对/变量头 → 项目外 ask。
		{"Write 转义盘根路径判外 ask", "Write", "", `\$Recycle.Bin\x.txt`, DecisionAsk, "R-write"},
		{"Write 转义 $HOME 判外 ask", "Write", "", `\$HOME/x`, DecisionAsk, "R-write"},
		{"Write 转义变量头判外 ask", "Write", "", `\$X/y`, DecisionAsk, "R-write"},
		// RB1 回归：Bash 命令面字面语义不变。
		{"Bash 字面转义 $ 相对路径放行回归", "Bash", `rm -rf \$X/y`, "", DecisionAllow, ""},
		{"Bash 单引号字面 $ 放行回归", "Bash", `rm -rf '$X/y'`, "", DecisionAllow, ""},
		// RB2：PS 包裹形态 \$ 不字面化，恢复 varhead deny（deny 档与基线一致）。
		{"PS 双引号转义 $ Remove-Item deny", "Bash", `powershell -Command "Remove-Item \$p/x"`, "", DecisionDeny, "R-del"},
		{"PS 单引号转义 $ rm deny", "Bash", `powershell -Command 'rm \$p/x'`, "", DecisionDeny, "R-del"},
		{"PS 双引号转义 $ Set-Content deny", "Bash", `powershell -Command "Set-Content \$p/x"`, "", DecisionDeny, "R-write"},
		{"PS cmd del 内层转义 $ deny", "Bash", `cmd //c del \$x\y`, "", DecisionDeny, "R-del"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, tc.command, tc.filePath, cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want || v.Rule != tc.wantRule {
				t.Fatalf("得 %v/%s（paths=%v reason=%q），want %v/%s",
					v.Decision, v.Rule, v.Paths, v.Reason, tc.want, tc.wantRule)
			}
		})
	}
}
