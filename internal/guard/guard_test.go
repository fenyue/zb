// guard 表驱动测试：纯函数零 IO（t.Setenv 控制 USERPROFILE/TEMP），
// 覆盖判定次序矩阵（deny 优先 ask）、七规则正反例、Write/Edit 两态、
// Bash 写目标提取、ask JSON 契约、fail-open、保护名单标注、留痕 JSONL。
package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// guardEnv 固定测试环境：假 home、假 TEMP（路径本身不必真实存在——判定
// 是纯字符串运算）。
func guardEnv(t *testing.T) (projectRoot, cwd string, tempDirs, protects []string) {
	t.Helper()
	t.Setenv("USERPROFILE", `C:\Users\u`)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", `C:\Users\u\AppData\Local\Temp`)
	t.Setenv("TMP", `C:\Users\u\AppData\Local\Temp`)
	return `F:\proj`, `F:\proj`, EnvTempDirs(), []string{
		`E:\.zcode_data`, `E:\.zcode_tool`, `C:\Users\u\.zcode`, `C:\Users\u\.agents`,
	}
}

func TestAnalyzeBashMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name      string
		command   string
		want      Decision
		wantRule  string
		reasonHas []string // 非 allow 时 Reason 必含的子串
	}{
		// —— R-del allow（项目内，多形态归一化） ——
		{"项目内 Windows 形态", `rm -rf F:\proj\build`, DecisionAllow, "", nil},
		{"项目内正斜杠", `rm -rf F:/proj/build`, DecisionAllow, "", nil},
		{"项目内 MSYS 挂载", `rm -rf /f/proj/build`, DecisionAllow, "", nil},
		{"项目根本身", `rm -rf F:/proj`, DecisionAllow, "", nil},
		{"bare 名=cwd 相对", `rm -rf build`, DecisionAllow, "", nil},
		{"bare 通配符", `rm -rf build/ *.o`, DecisionAllow, "", nil},
		{"相对 ./ 消解", `rm ./sub/../x`, DecisionAllow, "", nil},
		{"项目内通配符前缀", `rm /f/proj/*.log`, DecisionAllow, "", nil},
		{"非删除命令", `ls -la /e/data && cat /e/data/x`, DecisionAllow, "", nil},
		{"rm 无路径参数", `rm -rf`, DecisionAllow, "", nil},
		{"引号内分号不拆段", `rm "F:/proj/a;b"`, DecisionAllow, "", nil},
		{"重定向 /dev/null 与 2>&1", `rm -rf F:/proj/build > /dev/null 2>&1`, DecisionAllow, "", nil},
		{"双引号内路径", `rm -rf "F:/proj/a b"`, DecisionAllow, "", nil},
		{"-- 结束 flag", `rm -- -weird F:/proj/x`, DecisionAllow, "", nil},
		{"find -delete 项目内", `find . -name '*.o' -delete`, DecisionAllow, "", nil},
		{"find 项目内管道 xargs rm", `find . -name '*.o' | xargs rm -f`, DecisionAllow, "", nil},
		{"cmd /c rd 项目内", `cmd /c rd /s /q F:\proj\tmp`, DecisionAllow, "", nil},
		{"pwsh Remove-Item 项目内", `pwsh Remove-Item F:/proj/x`, DecisionAllow, "", nil},
		{"powershell 非删除命令", `powershell -Command Get-ChildItem E:\outside`, DecisionAllow, "", nil},

		// —— 系统临时区（R-del/R-write 共同放行区） ——
		{"MSYS /tmp", `rm -rf /tmp/junk`, DecisionAllow, "", nil},
		{"$TMP 形态", `rm -rf $TMP/junk`, DecisionAllow, "", nil},
		{"${TEMP} 形态", `rm -rf ${TEMP}\junk`, DecisionAllow, "", nil},
		{"tempDirs 原生比对", `rm -rf "C:\Users\u\AppData\Local\Temp\x"`, DecisionAllow, "", nil},
		{"重定向目标 $TMP", `echo x > $TMP/log`, DecisionAllow, "", nil},

		// —— R-del ask（原删除围栏 deny→ask，A6 用户决策） ——
		{"其他盘删除", `rm -rf /e/data/x`, DecisionAsk, "R-del", []string{"/e/data/x", "需用户批准"}},
		{"home 文件", `rm $HOME/secret.txt`, DecisionAsk, "R-del", []string{"$HOME/secret.txt"}},
		{"波浪号 home", `rm ~/secret.txt`, DecisionAsk, "R-del", nil},
		{"Windows 绝对路径", `rm -rf C:\Windows\System32\x`, DecisionAsk, "R-del", []string{`C:\Windows\System32\x`}},
		{"链上任一违规整条 ask", `rm -rf /e/x && rm F:/proj/y`, DecisionAsk, "R-del", []string{"/e/x"}},
		{"分隔符边界不误匹配", `rm -rf /f/proj-evil`, DecisionAsk, "R-del", []string{"/f/proj-evil"}},
		{"通配符取字面前缀", `rm -rf /e/outside/*.log`, DecisionAsk, "R-del", []string{"/e/outside/*.log"}},
		// 首段即变量（R1 语义重构，2026-09-18 用户拍板，推翻修复轮 ② 保守
		// ask）：锚定前缀为空=归属完全无法判定 → 升格 deny+全路径展开指引；
		// 中缀/尾缀变量按锚定前缀归类（矩阵见 TestVarAnchoredPrefixMatrix）。
		{"首段 $VAR deny", `rm -rf $MYDATA/x`, DecisionDeny, "R-del", []string{"$MYDATA", "全路径展开", "tmp/..."}},
		{"首段 ${VAR} deny", `rm -rf ${SECRET_DIR}/y`, DecisionDeny, "R-del", []string{"${SECRET_DIR}", "全路径展开"}},
		{"已识别 $TMP 仍白名单", `rm -rf $TMP/junk2`, DecisionAllow, "", nil},
		{"trash 项目外（覆盖面成员）", `trash /e/data/x`, DecisionAsk, "R-del", []string{"/e/data/x"}},
		{"find -delete 项目外", `find /e/data -name '*.log' -delete`, DecisionAsk, "R-del", []string{"/e/data"}},
		{"find 管道 xargs rm 上游传播", `find /e/data | xargs rm`, DecisionAsk, "R-del", []string{"/e/data"}},
		{"裸 xargs rm 目标不可判定", `xargs rm`, DecisionAsk, "R-del", []string{"无法静态核验"}},
		{"cmd //c del 项目外", `cmd //c del /q E:\outside\x`, DecisionAsk, "R-del", []string{`E:\outside\x`}},
		// 引号串内层：cmd /c 自行按空格分词，空格路径拆词后仍保守 ask。
		{"cmd //c 引号串内层", `cmd //c "del E:\a b"`, DecisionAsk, "R-del", []string{`E:\a`}},
		{"cmd //c 链式内层", `cmd //c del F:\proj\x && del E:\y`, DecisionAsk, "R-del", []string{`E:\y`}},
		{"powershell Remove-Item 项目外", `powershell -Command Remove-Item -Recurse -Force E:\outside`, DecisionAsk, "R-del", []string{`E:\outside`}},
		{"powershell -Path 值形态", `powershell -Command "Remove-Item -Path 'E:\out side' -Recurse"`, DecisionAsk, "R-del", []string{`E:\out side`}},

		// —— R-write deny 化（2026-10-21）：Bash 写目标（cp/mv/install 目标端/
		// touch/tee/重定向）项目外直接拒绝，不再弹 ask ——
		{"cp 目标端项目外", `cp F:/proj/a /e/dst`, DecisionAsk, "R-write", []string{"/e/dst"}},
		{"cp 源项目外目标项目内放行", `cp /e/src F:/proj/a`, DecisionAllow, "", nil},
		{"mv 目标端项目外", `mv F:/proj/a /e/dst`, DecisionAsk, "R-write", []string{"/e/dst"}},
		{"cp -t 目标目录项目外", `cp -t /e/dir a b`, DecisionAsk, "R-write", []string{"/e/dir"}},
		// B2 定稿 8：复合短簇含 t（-rt）=目标目录 flag，值=下一 token——此前
		// -rt 整簇被跳过致目标误取末操作数（源端）漏拦（reviewer 遗留边缘）。
		{"cp -rt 复合簇目标目录项目外", `cp -rt /e/dir src`, DecisionAsk, "R-write", []string{"/e/dir"}},
		{"cp -rt 复合簇目标项目内放行", `cp -rt F:/proj/dir src /e/src2`, DecisionAllow, "", nil},
		{"mv -rt 复合簇目标目录项目外", `mv -rt /e/dir a`, DecisionAsk, "R-write", []string{"/e/dir"}},
		// 修复轮 ⑤：t 非末位的附着形态（-tDIR/-rtDIR）取 t 之后剩余串作目标。
		{"cp -tE:/x 附着形态目标项目外", `cp -tE:/x a b`, DecisionAsk, "R-write", []string{"E:/x"}},
		{"cp -rtE:/y 附着形态目标项目外", `cp -rtE:/y a`, DecisionAsk, "R-write", []string{"E:/y"}},
		{"cp -t 附着形态目标项目内放行", `cp -tF:/proj/dir a`, DecisionAllow, "", nil},
		{"cp -rv 无 t 簇目标=末操作数", `cp -rv F:/proj/a /e/dst`, DecisionAsk, "R-write", []string{"/e/dst"}},
		{"cp -T 大写非目标目录语义", `cp -T /e/src F:/proj/a`, DecisionAllow, "", nil},
		{"install 目标端项目外", `install -m 644 a /e/bin/x`, DecisionAsk, "R-write", []string{"/e/bin/x"}},
		{"touch 项目外", `touch /e/x`, DecisionAsk, "R-write", []string{"/e/x"}},
		{"touch 项目内", `touch F:/proj/a`, DecisionAllow, "", nil},
		{"touch -r 参考文件值跳过", `touch -r /e/ref F:/proj/a`, DecisionAllow, "", nil},
		{"tee 项目外", `tee /e/x`, DecisionAsk, "R-write", []string{"/e/x"}},
		{"tee -a 项目外", `tee -a /e/x`, DecisionAsk, "R-write", []string{"/e/x"}},
		{"重定向项目外", `echo x > /e/log`, DecisionAsk, "R-write", []string{"/e/log"}},
		{"追加重定向项目外", `echo x >> /e/log`, DecisionAsk, "R-write", []string{"/e/log"}},
		{"stderr 重定向项目外", `go build 2> /e/err`, DecisionAsk, "R-write", []string{"/e/err"}},
		{"重定向 /dev/null 放行", `echo x > /dev/null`, DecisionAllow, "", nil},
		// 复合词重定向 a>b（warning 修复④：此前整词跳过，R-redirect-src/
		// R-write 双漏拦——现目标一律提取，按两条规则各自语义断言）。
		{"复合词重定向改项目内源码=deny", `echo x>F:/proj/a.go`, DecisionDeny, "R-redirect-src", []string{"F:/proj/a.go"}},
		{"复合词重定向项目外=deny", `echo x>/e/a.go`, DecisionAsk, "R-write", []string{"/e/a.go"}},
		{"复合词非源码后缀放行", `echo x>F:/proj/a.txt`, DecisionAllow, "", nil},
		{"项目内重定向非源码后缀", `cat /e/src > F:/proj/out.txt`, DecisionAllow, "", nil},
		{"rm 项目内+重定向项目外=deny R-write", `rm -rf build > /e/log 2>&1`, DecisionAsk, "R-write", []string{"/e/log"}},

		// —— 档 0 空引号/纯空白目标（2026-11-24 写入三档，闲时/正常一致 deny）——
		// 此前分词器剥引号后空 token 被静默丢弃，`echo x > ""` 判 allow（漏放面）。
		{"空双引号重定向 deny", `echo x > ""`, DecisionDeny, "R-write", []string{"写入目标不明确"}},
		{"空单引号重定向 deny", `echo x > ''`, DecisionDeny, "R-write", []string{"写入目标不明确"}},
		{"纯空白双引号重定向 deny", `echo x > "  "`, DecisionDeny, "R-write", []string{"写入目标不明确"}},
		{"附着空引号重定向 deny", `echo x>""`, DecisionDeny, "R-write", []string{"写入目标不明确"}},
		{"拼接词空引号不算", `echo x > ""f`, DecisionAllow, "", nil},
		{"2>&1 fd dup 回归放行", `go build > /dev/null 2>&1`, DecisionAllow, "", nil},
		{"首段裸变量 varhead deny 回归", `echo x > $f`, DecisionDeny, "R-write", []string{"全路径展开"}},
		{"波浪线 home 归一项目外 ask 回归", `echo x > ~/out.txt`, DecisionAsk, "R-write", nil},

		// —— R-taskkill deny（#175 通杀教训） ——
		{"taskkill //IM 通杀", `taskkill //IM node.exe`, DecisionDeny, "R-taskkill", []string{"taskkill", "#175"}},
		{"taskkill /IM 单斜杠形态", `taskkill /IM node.exe /F`, DecisionDeny, "R-taskkill", []string{"//PID"}},
		{"cmd //c 内层 taskkill /IM", `cmd //c "taskkill /IM zb.exe"`, DecisionDeny, "R-taskkill", nil},
		{"taskkill //PID 定点放行", `taskkill //PID 1234`, DecisionAllow, "", nil},
		{"taskkill /F /PID 放行", `taskkill /F /PID 5`, DecisionAllow, "", nil},

		// —— R-pyc deny（#147 转义链路） ——
		{"python -c 含反斜杠", `python -c "print('a\\b')"`, DecisionDeny, "R-pyc", []string{"#147", "Write"}},
		{"python3 -c 单引号反斜杠", `python3 -c 'print("x\\y")'`, DecisionDeny, "R-pyc", nil},
		{"py -c 多行", "py -c \"line1\nline2\"", DecisionDeny, "R-pyc", nil},
		// warning 修复②：附着形态 -c'...' 与多 -c 全量扫描（后者生效）。
		{"python -c 附着形态反斜杠", `python -c'print("x\\y")'`, DecisionDeny, "R-pyc", nil},
		{"python -c 附着形态多行", "python -c'x\ny'", DecisionDeny, "R-pyc", nil},
		{"多 -c 后者生效含险", `python -c print(1) -c 'print("a\\b")'`, DecisionDeny, "R-pyc", nil},
		{"-c 附着形态纯净放行", `python -c'print(1)'`, DecisionAllow, "", nil},
		{"python -c 纯净放行", `python -c "print(1)"`, DecisionAllow, "", nil},
		{"py -3 -c 放行", `py -3 -c "print(1)"`, DecisionAllow, "", nil},
		{"python 脚本文件放行", `python F:/proj/x.py`, DecisionAllow, "", nil},
		// 2026-09-19 漏拦修复（两实败同型）：段首 env 赋值前导剥离 +
		// 局部 .exe 识别 + 段原文 \" 补判（tokenize 剥 \" 转义丢信号）。
		{"env 前缀 python -c 反斜杠", `PYTHONUTF8=1 python -c "print('a\\b')"`, DecisionDeny, "R-pyc", nil},
		{"env 前缀 python -c 多行", "PYTHONUTF8=1 python -c \"line1\nimport re\"", DecisionDeny, "R-pyc", nil},
		{"env 前缀实败形态 嵌套引号剥转义", `PYTHONUTF8=1 python -c "import sqlite3; con=sqlite3.connect(r'E:/x.db'); con.execute(\"select 1\")"`, DecisionDeny, "R-pyc", nil},
		{"全路径 python.exe 多行", "/c/pyenv/versions/3.14/python.exe -c \"x\nimport json\"", DecisionDeny, "R-pyc", nil},
		{"python.exe 附着 -c 反斜杠", `python.exe -c'print("x\\y")'`, DecisionDeny, "R-pyc", nil},
		{"py.exe -c 多行", "py.exe -c \"a\nb\"", DecisionDeny, "R-pyc", nil},
		{"env 前缀多赋值连续", `LANG=C PYTHONUTF8=1 python -c 'x\ny'`, DecisionDeny, "R-pyc", nil},
		{"&& 链段内 env 前缀 python -c", `cd /x && PYTHONUTF8=1 python -c 'a\\b'`, DecisionDeny, "R-pyc", nil},
		{"实参 VAR= 不误剥", `python script.py VAR=1`, DecisionAllow, "", nil},
		{"env 前缀剥离后脚本文件放行", `PYTHONUTF8=1 python F:/proj/x.py`, DecisionAllow, "", nil},
		{"env 前缀纯净 -c 放行", `PYTHONUTF8=1 python -c "print(1)"`, DecisionAllow, "", nil},
		{"python.exe 纯净 -c 放行", `python.exe -c "print(1)"`, DecisionAllow, "", nil},

		// —— R-sed deny ——
		{"sed -i", `sed -i s/a/b/ F:/proj/x`, DecisionDeny, "R-sed", []string{"Edit"}},
		{"sed --in-place", `sed --in-place s/a/b/ x`, DecisionDeny, "R-sed", nil},
		{"sed -i.bak 后缀形态", `sed -i.bak s/a/b/ x`, DecisionDeny, "R-sed", nil},
		{"sed 流式放行", `sed s/a/b/ F:/proj/x`, DecisionAllow, "", nil},

		// —— R-redirect-src deny（#180 重定向改源码） ——
		{"重定向改 main.go", `echo x > F:/proj/main.go`, DecisionDeny, "R-redirect-src", []string{"F:/proj/main.go", "#180"}},
		{"追加重定向改 .py", `echo x >> F:/proj/sub/a.py`, DecisionDeny, "R-redirect-src", nil},
		// B2 定稿 7：json/yaml/yml/toml 移出 deny 后缀清单（数据文件非 #180
		// 事故面，项目内放行；项目外 R-write deny 化后直接拒绝）。
		{"项目内 .json 放行", `go build 2> F:/proj/out.json`, DecisionAllow, "", nil},
		{"项目内 .yaml 放行", `echo x > F:/proj/conf.yaml`, DecisionAllow, "", nil},
		{"项目内 .toml 放行", `echo x > F:/proj/cfg.toml`, DecisionAllow, "", nil},
		{"项目外 .json 仍拒（deny 化）", `echo x > /e/out.json`, DecisionAsk, "R-write", []string{"/e/out.json"}},
		{"tmp/ 下源码后缀排除", `echo x > F:/proj/tmp/x.go`, DecisionAllow, "", nil},
		{"/dev/null 排除", `echo x > /dev/null`, DecisionAllow, "", nil},
		// 2026-11-03 修复（candidate 140 四连误报根因）：字面分支漏了
		// 「allowed 面的非项目根锚定区」豁免——系统 TEMP 下 .ps1 源码后缀
		// 目标落后缀判定被本规则 deny，与注释声明的「TEMP 走 R-write
		// 豁免语义」（变量分支行为）相悖。
		{"系统 TEMP 源码后缀放行（140 修复）", `echo x > /c/Users/u/AppData/Local/Temp/_verify.ps1`, DecisionAllow, "", nil},
		{"系统 TEMP Windows 形态 .ps1 放行", `echo x > C:\Users\u\AppData\Local\Temp\x.ps1`, DecisionAllow, "", nil},
		{"系统 TEMP 下 .go 亦放行", `go build > /c/Users/u/AppData/Local/Temp/out.go 2>&1`, DecisionAllow, "", nil},
		{"非源码后缀放行", `echo x > F:/proj/build.log`, DecisionAllow, "", nil},
		{"项目外源码后缀归 deny 面", `echo x > /e/main.go`, DecisionAsk, "R-write", []string{"/e/main.go"}},
		{"$VAR 首段重定向 deny（R1 升格，2026-11-15 三策后仍 deny）", `echo x > $MYVAR/out.log`, DecisionDeny, "R-write", []string{"$MYVAR", "全路径展开"}},
		// R1 收尾补洞（2026-09-18）：含未知变量 token 不再整体跳过——新锚定
		// 语义下项目内变量目标被 R-write 放行，`> internal/x_$f.go` 曾逃过
		// 源码保护；改按字面尾段后缀判定：源码后缀即 deny（token 经
		// sanitizeVarToken 清洗展示），非源码后缀不命中继续走锚定语义。
		{"含变量项目内源码后缀 deny", `echo x > internal/x_$f.go`, DecisionDeny, "R-redirect-src", []string{"#180", "internal/x_$f.go"}},
		{"含变量非源码后缀走锚定 allow", `echo x > tmp/out_$f.txt`, DecisionAllow, "", nil},
		{"首段变量+源码后缀尾段判定 deny", `echo x > $f.go`, DecisionDeny, "R-redirect-src", []string{"$f.go"}},
		{"变量源码后缀大写折叠 deny", `echo x > internal/x_$f.GO`, DecisionDeny, "R-redirect-src", nil},
		// R1 评审修复（2026-09-18）：变量分支与字面分支同构——锚定前缀
		// 归一后判定归属，不再尾段后缀无条件 deny。
		{"变量锚定项目 tmp/ 同字面放行", `echo x > tmp/x_$f.go`, DecisionAllow, "", nil},
		{"变量锚定项目外归常规 deny", `echo x > /e/other/x-$n.go`, DecisionAsk, "R-write", []string{"/e/other/x-$n.go"}},
		{"绝对路径变量锚定项目内 deny", `echo x > F:/proj/internal/x_$f.go`, DecisionDeny, "R-redirect-src", nil},

		// —— R-gitsecret deny（密钥禁入库） ——
		{"git add secret/ 路径段", `git add secret/openai-key.txt`, DecisionDeny, "R-gitsecret", []string{"secret/openai-key.txt"}},
		{"git add 混合路径含 secret/", `git add src/main.go secret/k.txt`, DecisionDeny, "R-gitsecret", []string{"secret/k.txt"}},
		{"git commit -m 值跳过+secret 命中", `git commit -m "add api key" secret/k.txt`, DecisionDeny, "R-gitsecret", []string{"secret/k.txt"}},
		{"git commit -am 消息值跳过", `git commit -am "修改 secret 处理"`, DecisionAllow, "", nil},
		{"git add api-key.txt 文件名模式", `git add api-key.txt`, DecisionDeny, "R-gitsecret", []string{"api-key.txt"}},
		{"git add apikey.txt 词内 api 前缀仍命中", `git add apikey.txt`, DecisionDeny, "R-gitsecret", nil},
		{"git add openai-key.txt 仍命中", `git add openai-key.txt`, DecisionDeny, "R-gitsecret", nil},
		{"git add token.env 文件名模式", `git add token.env`, DecisionDeny, "R-gitsecret", nil},
		// blocker 修复：词边界正则——keyboard/monkey/tokenize/mytoken 均为
		// 无边界子串，放行（reviewer 命中矩阵：九真密钥保留、三误杀全消）。
		{"git add keyboard.go 词边界放行", `git add src/keyboard.go`, DecisionAllow, "", nil},
		{"git add monkey.sh 词边界放行", `git add monkey.sh`, DecisionAllow, "", nil},
		{"git add tokenize.py 词边界放行", `git add tools/tokenize.py`, DecisionAllow, "", nil},
		{"git add mytoken.env 边界语义放行", `git add mytoken.env`, DecisionAllow, "", nil},
		// secret/ 路径段整段比对（容忍 -/_ 边界连接符，消除 notsecret/ 误拦）。
		{"notsecret/ 路径段整段比对放行", `git add notsecret/k.txt`, DecisionAllow, "", nil},
		{"api-secret/ 连接符边界命中", `git add api-secret/k.txt`, DecisionDeny, "R-gitsecret", nil},
		{"api_secret/ 下划线连接符命中", `git add api_secret/k.txt`, DecisionDeny, "R-gitsecret", nil},
		// warning 修复③：附着消息形态 -m"msg" 值在同 token，不吞下一 token。
		{"git commit -m 附着消息+secret 命中", `git commit -m"fix" secret/k.txt`, DecisionDeny, "R-gitsecret", []string{"secret/k.txt"}},
		{"git commit --message=x 附着长形态仍命中路径", `git commit --message=x secret/k.txt`, DecisionDeny, "R-gitsecret", []string{"secret/k.txt"}},
		{"git add 普通路径放行", `git add src/main.go`, DecisionAllow, "", nil},
		{"git 非暂存子命令放行", `git status`, DecisionAllow, "", nil},
		{"git add . 放行", `git add .`, DecisionAllow, "", nil},

		// —— 判定次序：deny 规则全判优先于 ask 面 ——
		{"ask 后段+deny 尾段=deny", `rm /e/x && taskkill //IM a.exe`, DecisionDeny, "R-taskkill", nil},
		{"deny 首段+ask 尾段=deny", `echo x > F:/proj/main.go && rm /e/x`, DecisionDeny, "R-redirect-src", nil},
		{"cmd 内层 ask+顶层 deny=deny", `cmd //c "rm /e/x" && taskkill /IM a`, DecisionDeny, "R-taskkill", nil},
		{"同段双命中=deny", `rm /e/x > F:/proj/main.go`, DecisionDeny, "R-redirect-src", []string{"F:/proj/main.go"}},

		// —— fail-open ——
		{"command 空", ``, DecisionAllow, "", nil},
		{"纯空白 command", `   `, DecisionAllow, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q) decision=%v want %v（rule=%s reason=%q）", tc.command, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
			if tc.want != DecisionAllow {
				for _, sub := range tc.reasonHas {
					if !strings.Contains(v.Reason, sub) {
						t.Fatalf("%s 理由缺子串 %q，得：%q", ruleLabel(tc.want), sub, v.Reason)
					}
				}
				if !strings.Contains(v.Reason, "建议") {
					t.Fatalf("理由应含建议指引：%q", v.Reason)
				}
			}
		})
	}
}

func ruleLabel(d Decision) string {
	switch d {
	case DecisionDeny:
		return "deny"
	case DecisionAsk:
		return "ask"
	}
	return "allow"
}

// TestOffPeakWriteTiers 写入三档（2026-11-24）：offpeak=false 回归组（默认
// 零值=现行为一字不动：项目外 ask、varhead/空引号档 0 deny、项目内 allow、
// 白名单短路）与 offpeak=true 组（项目外∧白名单外 ask 折 deny+闲时文案；
// 档 0 优先级高于档 1——varhead/空引号保持各自文案；白名单命中短路全收紧；
// `> ~` home 归一后项目外同样折档）。
func TestOffPeakWriteTiers(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`}}
	const outsideCmd = `echo x > /e/outside.log`
	const offPeakReason = "闲时任务禁止写入"

	// —— offpeak=false 回归组（AnalyzeSession 默认零值，现行为零变更） ——
	if v := AnalyzeSession("Bash", outsideCmd, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionAsk {
		t.Fatalf("offpeak=false 项目外写应 ask 回归：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSession("Write", "", "F:/outside.txt", "x", cwd, root, "", temps, protects, rf); v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("offpeak=false Write 项目外应 ask 回归：得 %v/%s", v.Decision, v.Rule)
	}
	if v := AnalyzeSession("Bash", `echo x > $f`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "R-write" || !strings.Contains(v.Reason, "全路径展开") {
		t.Fatalf("offpeak=false varhead 应 deny 原文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSession("Bash", `echo x > ""`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || !strings.Contains(v.Reason, "写入目标不明确") {
		t.Fatalf("offpeak=false 空引号应档 0 deny：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSession("Bash", `echo x > ~/out.txt`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionAsk {
		t.Fatalf("offpeak=false > ~ 应 ask 回归：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSession("Bash", `echo x > /e/.zcode_tool/out.txt`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("offpeak=false 白名单命中应放行留痕：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}

	// —— offpeak=true 组（AnalyzeSessionOffPeak 分流） ——
	if v := AnalyzeSessionOffPeak("Bash", outsideCmd, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || !strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offpeak=true 项目外写应 deny+闲时文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSessionOffPeak("Write", "", "F:/outside.txt", "x", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || !strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offpeak=true Write 项目外应 deny+闲时文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 档 0 优先于档 1：varhead/空引号保持各自文案，不被闲时文案覆盖。
	if v := AnalyzeSessionOffPeak("Bash", `echo x > $f`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || !strings.Contains(v.Reason, "全路径展开") || strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offpeak=true varhead 应保持档 0 文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSessionOffPeak("Bash", `echo x > ""`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || !strings.Contains(v.Reason, "写入目标不明确") || strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offpeak=true 空引号应保持档 0 文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 项目内写放行；`> ~` home 归一后项目外 → 闲时 deny。
	if v := AnalyzeSessionOffPeak("Bash", `echo x > tmp/out.txt`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("offpeak=true 项目内写应放行：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	if v := AnalyzeSessionOffPeak("Bash", `echo x > ~/out.txt`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionDeny || !strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offpeak=true > ~ 应 deny+闲时文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 白名单命中短路全收紧：allow_paths 出口在全收紧之上（放行留痕）。
	if v := AnalyzeSessionOffPeak("Bash", `echo x > /e/.zcode_tool/out.txt`, "", "", cwd, root, "", temps, protects, rf); v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("offpeak=true 白名单命中应放行留痕：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
}

// TestAnalyzeMCPOffPeak MCP 通道闲时折档（2026-11-25 残面收敛）：offPeak
// 透传 run_exec/net_fetch/通用写型键三路——闲时项目外写 ask 折 deny+闲时
// 文案；offPeak=false 现行为零变更（项目外仍 ask）。run_script 载荷恒 deny
// 不折档（R-inline-write 无 ask 面）。
func TestAnalyzeMCPOffPeak(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	const offPeakReason = "闲时任务禁止写入"

	// offPeak=false 回归组：net_fetch save_to 项目外仍 ask（现状零变更）。
	if v := AnalyzeMCP("mcp__zb__net_fetch", map[string]any{
		"url": "https://x/a.bin", "save_to": `F:\outside\a.bin`,
	}, cwd, root, "", temps, protects, RulesFile{}, false); v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("offPeak=false net_fetch 项目外应 ask 回归：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// offPeak=true：net_fetch save_to 项目外 → deny+闲时文案。
	if v := AnalyzeMCP("mcp__zb__net_fetch", map[string]any{
		"url": "https://x/a.bin", "save_to": `F:\outside\a.bin`,
	}, cwd, root, "", temps, protects, RulesFile{}, true); v.Decision != DecisionDeny || !strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offPeak=true net_fetch 项目外应 deny+闲时文案：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// offPeak=true：run_exec argv 写面项目外 → deny。
	if v := AnalyzeMCP("mcp__zb__run_exec", map[string]any{
		"exe": "cp", "args": []any{"README.md", `F:\outside\a.txt`}, "cwd": cwd,
	}, cwd, root, "", temps, protects, RulesFile{}, true); v.Decision != DecisionDeny || !strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offPeak=true run_exec 项目外写应 deny：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// offPeak=true：通用写型键（output_path）项目外 → deny。
	if v := AnalyzeMCP("mcp__plugin_video-agent-kit_video-edit__video_basic_operation", map[string]any{
		"operation": "trim", "input_path": cwd + `\a.mp4`, "output_path": `F:\outside\a.mp4`,
	}, cwd, root, "", temps, protects, RulesFile{}, true); v.Decision != DecisionDeny || !strings.Contains(v.Reason, offPeakReason) {
		t.Fatalf("offPeak=true 通用写型键项目外应 deny：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
}

// T2 缺口 B 包级锚（2026-09-19）：stdin cwd 为 MSYS 盘符形态（/f/proj/sub）
// 时相对路径 cleanJoin 须与盘符形态 roots 同型——修复前 cwd 保持 MSYS
// 形态，prefixMatch 必失败，项目内相对路径误判外部 ask。
func TestNormalizeMSYSCwdRelativePath(t *testing.T) {
	root, _, temps, protects := guardEnv(t)
	v := Analyze("Bash", `echo x > ../out.txt`, "", "/f/proj/sub", root, temps, protects, RulesFile{})
	if v.Decision != DecisionAllow {
		t.Fatalf("MSYS 形态 cwd+项目内相对路径应放行：得 %v/%s", v.Decision, v.Reason)
	}
}

// tmp/ 排除语义（tester 修复⑥）：按目标相对项目根的首路径段判定——项目根
// 自身路径含 tmp 段（F:/wrk/tmp/proj）时，src 下源码仍受 R-redirect-src
// 保护，仅真正的 tmp/ 首段目录排除。
func TestRedirectSrcTmpSegmentSemantics(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	root2, cwd2 := `F:\wrk\tmp\proj`, `F:\wrk\tmp\proj` // 项目根本身含 tmp 段
	cases := []struct {
		name    string
		root    string
		cwd     string
		command string
		want    Decision
	}{
		{"根含 tmp 段但 src 首段仍 deny", root2, cwd2, `echo x > F:/wrk/tmp/proj/src/main.go`, DecisionDeny},
		{"根含 tmp 段相对路径仍 deny", root2, cwd2, `echo x > main.go`, DecisionDeny},
		{"根含 tmp 段真正 tmp/ 首段排除", root2, cwd2, `echo x > F:/wrk/tmp/proj/tmp/x.go`, DecisionAllow},
		{"常规根 tmp/ 首段排除（回归）", root, cwd, `echo x > F:/proj/tmp/x.go`, DecisionAllow},
		{"常规根 src 仍 deny（回归）", root, cwd, `echo x > F:/proj/src/x.go`, DecisionDeny},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", tc.cwd, tc.root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q, root=%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, tc.root, v.Decision, tc.want, v.Rule, v.Reason)
			}
		})
	}
}

// TestRedirectSrcVarAnchorIsomorphism R1 评审修复（2026-09-18）：
// R-redirect-src 变量分支与字面分支同构——锚定前缀（首个未知变量前的
// 字面子串）判定归属：项目内非 tmp 进后缀 deny；项目 tmp/ 放行（同字面）；
// 项目外/白名单/TEMP 不进源码 deny 面（R-write 锚定语义：项目外常规 ask
// 文案、白名单/TEMP 豁免留痕放行）；锚定空（首段变量）保守 deny 维持。
// 含 sanitizeVarToken 盘符冒号守卫（deny Paths 精确值不被毁形）。
func TestRedirectSrcVarAnchorIsomorphism(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`}}

	// 项目 tmp/：变量形态同字面 tmp/x.go 放行。
	if v := Analyze("Bash", `echo x > tmp/x_$f.go`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("锚定项目 tmp/ 应放行（同字面）：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 项目内非 tmp（相对形态回归；绝对形态同面）。
	if v := Analyze("Bash", `echo x > internal/x_$f.go`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionDeny || v.Rule != "R-redirect-src" {
		t.Fatalf("锚定项目内相对路径应 deny：得 %v/%s", v.Decision, v.Rule)
	}
	// 项目外锚定：2026-11-15 三策后常规违规走 ask（弹窗；引擎补丁默认 1 分钟超时自动拒绝），非首段
	// 变量全路径展开文案。
	v := Analyze("Bash", `echo x > /e/other/x-$n.go`, "", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("锚定项目外应常规 ask：得 %v/%s", v.Decision, v.Rule)
	}
	if strings.Contains(v.Reason, "全路径展开") || !strings.Contains(v.Reason, "写入目标在项目外") {
		t.Fatalf("项目外锚定应常规项目外拒绝文案：%q", v.Reason)
	}
	// 白名单锚定：源码后缀也不再进 deny 面，R-write 豁免留痕放行。
	v = Analyze("Bash", `echo x > /e/.zcode_tool/t-$n.go`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("白名单锚定源码后缀应豁免放行留痕：得 %v/%s", v.Decision, v.Rule)
	}
	// TEMP 锚定：同走 R-write 豁免面（$TMP 已知名单，锚定归 tempDirs）。
	if v := Analyze("Bash", `echo x > $TMP/x-$f.go`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("TEMP 锚定应放行（R-write 豁免面）：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 首段变量（锚定空）：保守 deny 维持（#180 面不放松）。
	if v := Analyze("Bash", `echo x > $f.go`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionDeny || v.Rule != "R-redirect-src" {
		t.Fatalf("首段变量源码后缀应保守 deny：得 %v/%s", v.Decision, v.Rule)
	}
	// 盘符冒号守卫：deny Paths 精确值（剥冒号会毁形为 F/proj/x-$n.go）。
	v = Analyze("Bash", `echo x > F:/proj/x-$n.go`, "", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionDeny || v.Rule != "R-redirect-src" {
		t.Fatalf("项目根盘符形态应 deny：得 %v/%s", v.Decision, v.Rule)
	}
	if len(v.Paths) != 1 || v.Paths[0] != `F:/proj/x-$n.go` {
		t.Fatalf("盘符冒号应保留，Paths 精确值：%v", v.Paths)
	}
}

// Write/Edit/ApplyPatch 工具两态：file_path 项目外 deny（2026-10-21 ask→deny
// 化）/ 项目内与临时区放行。
func TestAnalyzeFileTools(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		tool     string
		filePath string
		want     Decision
		wantRule string
	}{
		{"Write 项目外", "Write", "/e/out/x.txt", DecisionAsk, "R-write"},
		{"Edit 项目外 Windows 形态", "Edit", `C:\Windows\sys.conf`, DecisionAsk, "R-write"},
		{"Write 项目内", "Write", `F:\proj\a.txt`, DecisionAllow, ""},
		{"Edit 项目内源码", "Edit", "F:/proj/src/x.go", DecisionAllow, ""},
		{"Write 临时区", "Write", "$TMP/x", DecisionAllow, ""},
		{"file_path 空 fail-open", "Write", "", DecisionAllow, ""},
		{"相对路径 cwd 项目内", "Edit", "src/x.go", DecisionAllow, ""},
		{"ApplyPatch 别名同面", "ApplyPatch", "/e/out/x.txt", DecisionAsk, "R-write"},
		{"非受管工具放行", "Read", "/e/out/x.txt", DecisionAllow, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, "", tc.filePath, cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%s,%q) decision=%v want %v（reason=%q）", tc.tool, tc.filePath, v.Decision, tc.want, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("rule=%q want %q", v.Rule, tc.wantRule)
			}
		})
	}
	// --dir 缺失（白名单基准缺）：Write 项目外也 fail-open 放行。
	if v := Analyze("Write", "", "/e/out/x.txt", cwd, "", temps, protects, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("--dir 缺失应放行，得 %v（%q）", v.Decision, v.Reason)
	}
}

func TestAnalyzeFailOpenNoDir(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	if v := Analyze("Bash", `rm -rf /e/data/x`, "", cwd, "", temps, protects, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("--dir 缺失应 fail-open 放行，得拦（%q）", v.Reason)
	}
	if v := Analyze("Bash", `rm -rf build`, "", "", root, temps, protects, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("cwd 缺失时相对删除应以项目根为基准放行，得拦（%q）", v.Reason)
	}
}

// 保护名单命中：ask 理由中专门标注「项目关键资源」（R-del，原 deny 断言
// 改 ask 后标注保留）。
func TestAnalyzeProtectHint(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	v := Analyze("Bash", `rm -rf E:\.zcode_data\db\x`, "", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionAsk || v.Rule != "R-del" {
		t.Fatalf("数据根删除应 ask（R-del），得 %+v", v)
	}
	for _, sub := range []string{"保护名单", "项目关键资源", "建议"} {
		if !strings.Contains(v.Reason, sub) {
			t.Fatalf("保护名单 ask 理由缺 %q：%q", sub, v.Reason)
		}
	}
	// 工具目录 / home 下 .zcode：同标注。
	if v := Analyze("Bash", `rm -rf /e/.zcode_tool/zb.exe`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionAsk || !strings.Contains(v.Reason, "保护名单") {
		t.Fatalf("工具目录删除应 ask+保护标注：%+v", v)
	}
	if v := Analyze("Bash", `cmd //c rd /s /q C:\Users\u\.zcode`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionAsk || !strings.Contains(v.Reason, "保护名单") {
		t.Fatalf(".zcode 删除应 ask+保护标注：%+v", v)
	}
	// Write 工具写数据根：R-write deny（2026-10-21 ask→deny 化）+ 保护标注
	// （h.protect 传递；A6 项目外增/删/改同面）。
	if v := Analyze("Write", "", `E:\.zcode_data\db\zkb-index.db`, cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionDeny || !strings.Contains(v.Reason, "保护名单") {
		t.Fatalf("Write 数据根应 deny+保护标注：%+v", v)
	}
}

// 四项误弹修复回归（2026-09-15 取证 guard-hits.jsonl）：B git -m/-F 消息
// 值剥离（消息内「> 路径」散文不得进重定向提取面）/ C 空设备独立 token
// 放行 / D 相对路径按 cwd 归一化的现状语义锁定（逃 cwd 到项目内放行、
// 项目外 ask、$VAR 优先级不变）。
func TestFalsePositiveFixes(t *testing.T) {
	_, _, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		root     string
		cwd      string
		command  string
		want     Decision
		wantRule string
	}{
		// —— B：git -m/-F 值剥离（15:48 实证复现：多行消息含「> /e/...」
		//     散文与 $VAR 散文，剥离前被提取为写目标→ask 误弹） ——
		{"commit 多行消息含重定向散文", `F:\proj`, `F:\proj`,
			"git commit -m \"feat: 修复\n\n- CLI 实测：mv $ts 后缀白名单路径→静默放行；\n- 「> /e/prose-out/x.go」保持 ask（#180 红线），\\$VAR 开头维持保守 ask。\" src/main.go",
			DecisionAllow, ""},
		{"commit -F 模板含重定向散文", `F:\proj`, `F:\proj`,
			`git commit -F "模板：> /e/tpl-out/x.md" src/main.go`, DecisionAllow, ""},
		{"commit -m 附着形态消息剥离", `F:\proj`, `F:\proj`,
			`git commit -m"fix > /e/x" src/main.go`, DecisionAllow, ""},
		{"commit --message= 附着长形态剥离", `F:\proj`, `F:\proj`,
			`git commit --message="见 > /e/x" src/main.go`, DecisionAllow, ""},
		// 剥离不得弱化 deny/ask 面：真实路径参数照判。
		{"commit 消息剥离后 secret 路径仍 deny", `F:\proj`, `F:\proj`,
			`git commit -m "add api key" secret/k.txt`, DecisionDeny, "R-gitsecret"},
		{"真实 mv 目标项目外仍 deny", `F:\proj`, `F:\proj`,
			`mv F:/proj/a /e/dst`, DecisionAsk, "R-write"},
		// R1 语义重构：尾缀 $ts 按锚定前缀归类——/e/dst- 锚定项目外 → 常规
		// 拒绝（deny 化后常规项目外文案，reason 断言见 TestVarAnchoredPrefixMatrix）。
		{"真实 mv 含 $VAR 锚定项目外仍 deny", `F:\proj`, `F:\proj`,
			`mv F:/proj/a /e/dst-$ts`, DecisionAsk, "R-write"},

		// —— C：空设备独立 token 放行（09-14 实证 cp 目标端误拦） ——
		{"cp 目标 /dev/null", `F:\proj`, `F:\proj`, `cp tmp_report.py /dev/null`, DecisionAllow, ""},
		{"cp 目标小写 nul 设备", `F:\proj`, `F:\proj`, `cp a nul`, DecisionAllow, ""},
		{"cp 目标大写 NUL 设备", `F:\proj`, `F:\proj`, `cp a NUL`, DecisionAllow, ""},
		{"rm /dev/null 无害放行", `F:\proj`, `F:\proj`, `rm -f /dev/null`, DecisionAllow, ""},
		{"非精确设备名仍拦", `F:\proj`, `F:\proj`, `cp a /dev/nullx`, DecisionDeny, "R-write"},
		{"cp 目标项目外仍 deny", `F:\proj`, `F:\proj`, `cp a /e/other/x`, DecisionAsk, "R-write"},

		// —— C2：$() 闭合粘尾剥离（2026-10-11 Mac 实证：curl -s -o /dev/null
		//     ...)/v1/models)" 的重定向目标粘 ) 被误判项目外写→ask 弹窗；
		//     剥离仅限尾部 ) ; & 三字符、仅用于空设备/目标判定面） ——
		{"重定向目标粘 ) 闭包剥壳放行", `F:\proj`, `F:\proj`,
			`at=$(curl -s http://x/api/login); echo "code -> $(curl -s -o /dev/null -w '%{http_code}' http://x/v1)"`, DecisionAllow, ""},
		{"裸 2>/dev/null) 剥壳放行", `F:\proj`, `F:\proj`, `echo x 2>/dev/null)`, DecisionAllow, ""},
		{"重定向目标粘 ); 双尾剥壳放行", `F:\proj`, `F:\proj`, `echo x >/dev/null);`, DecisionAllow, ""},
		{"重定向目标粘 & 尾剥壳放行", `F:\proj`, `F:\proj`, `{ echo x; } 2>/dev/null &`, DecisionAllow, ""},
		{"重定向目标粘 & 尾（token 内粘连）剥壳放行", `F:\proj`, `F:\proj`, `echo x 2>/dev/null&`, DecisionAllow, ""},

		// —— C4：heredoc 正文是 stdin 数据不是命令文本（2026-10-30 本会话两次
		//     提交被自己的围栏拒绝的根因：正文密钥词触发 R-gitsecret、正文
		//     并列操作符写法触发 R-write） ——
		{"heredoc 正文含密钥词不拦", `F:\proj`, `F:\proj`,
			"git commit -q -F - <<'EOF'\nfeat: add token support\nEOF", DecisionAllow, ""},
		{"heredoc 正文含重定向写法不拦", `F:\proj`, `F:\proj`,
			"git commit -F - <<'EOF'\nmsg 1>/dev/null、&>/dev/null、>|/dev/null\nEOF", DecisionAllow, ""},
		{"heredoc 正文含分号不被切段当命令", `F:\proj`, `F:\proj`,
			"cat <<'EOF'\nrm -rf /e/x; echo y | tee /e/z\nEOF", DecisionAllow, ""},
		{"heredoc 正文含带引号散文不拦", `F:\proj`, `F:\proj`,
			"git commit -F - <<\"EOF\"\nfix: 消息里的 \"引号\" 与 << 字样\nEOF", DecisionAllow, ""},
		{"heredoc 头行真重定向仍 deny", `F:\proj`, `F:\proj`,
			"cat <<EOF > /e/out/f\nhi\nEOF", DecisionAsk, "R-write"},
		{"heredoc 之后的命令仍判定", `F:\proj`, `F:\proj`,
			"git commit -F - <<'EOF'\nmsg\nEOF\necho x > /e/out/g", DecisionAsk, "R-write"},
		{"heredoc 正文里的密钥路径不误拦但 git add 真目标仍拦", `F:\proj`, `F:\proj`,
			"git add secret/k1.txt", DecisionDeny, "R-gitsecret"},
		{"剥壳后仍按真目标判定：字母粘连不剥仍拦", `F:\proj`, `F:\proj`, `echo x >/dev/nulle`, DecisionDeny, "R-write"},
		{"剥壳不放大拦截面：真项目外目标粘尾仍 deny", `F:\proj`, `F:\proj`, `echo x >/e/out/x.log)`, DecisionAsk, "R-write"},

		// —— C3：inline 重定向目标以空白收尾（2026-10-30 实测 deny 误报：
		//     双引号段被分词器剥壳拼接后 token 内保留字面空格，
		//     `"…|2>/dev/null 误判"` 的写目标被吞成「/dev/null 误判」，
		//     isNullDevice 精确匹配失败→归项目外写直接拒绝） ——
		{"双引号段 2>/dev/null 后接字面词放行", `F:\proj`, `F:\proj`,
			`rg -n "去掉重定向|2>/dev/null 误判" F:/proj | head -40`, DecisionAllow, ""},
		// 2026-11-23 三版：echo 的双引号内 > 是字面文本（bash 不写文件），
		// 非解释器头不再把引号内 > 当操作符（原「空白截断后取首词」判定
		// 对 echo/grep 类模式串是误报来源）。
		{"非解释器头引号内项目外路径是字面文本", `F:\proj`, `F:\proj`,
			`echo "x > /etc/hosts y"`, DecisionAllow, ""},
		{"空白截断后空设备仍放行且后续词不拖尾", `F:\proj`, `F:\proj`,
			`echo "x 2>/dev/null 尾巴"`, DecisionAllow, ""},

		// —— D：相对路径按 cwd 归一化（语义锁定） ——
		{"相对路径逃 cwd 落项目内放行", `F:\`, `F:\proj`, `cp out.json ../pending/x.json`, DecisionAllow, ""},
		{"相对路径逃 cwd 落项目外 deny", `F:\proj`, `F:\proj`, `cp out.json ../pending/x.json`, DecisionAsk, "R-write"},
		{"相对路径 .. 消解后项目内放行", `F:\proj`, `F:\proj\sub`, `cp x ../y/z.json`, DecisionAllow, ""},
		// R1 语义重构（2026-09-18 拍板，#180 保守项推翻）：相对路径尾缀 $V
		// 按锚定前缀归类——../pending/ 归一化落 f:/pending 在项目根 F:\ 子树
		// → 放行留痕（Decision=Allow 且带 Rule=R-write，action=allow 留痕）。
		{"相对路径+$VAR 锚定项目内放行留痕", `F:\`, `F:\proj`, `cp a ../pending/$V/x`, DecisionAllow, "R-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", tc.cwd, tc.root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q, root=%q, cwd=%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, tc.root, tc.cwd, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("rule=%q want %q", v.Rule, tc.wantRule)
			}
		})
	}
}

// TestQuotedRedirectAndDeviceFamilyMatrix 两族误报修复的固化矩阵：
// ① 伪设备白名单扩族（/dev/stderr、/dev/stdout、/dev/tty 精确形态 +
// /dev/fd/N 数字族）——与 /dev/null 同为无文件系统副目标的 POSIX 惯用法；
// 红线：/dev/ 前缀整体不放开（/dev/newfile 必须仍 ask）。
// ② 引号段内操作符分权（2026-09-22 返工，2026-11-23 三版收口）——单引号段
// bash 永不展开，>、2> 是字面参数不构成重定向（redirLive 掩码跳过）；双引号
// 段内 > 仅当整串是解释器内联脚本实参（powershell -Command / bash -c …）才
// live：bash 自身双引号内 > 永远字面，2026-11-23 实测构建命令
// `grep -E "vcxproj -> F:"` 因一律 live 误判写 F 盘；解释器实参面（$null 可
// 被环境赋值成敏感路径=变量替换攻击面）保留 live 提取写目标。红线：引号外
// 真重定向照判、裸变量目标照 deny（未展开变量防线不放松）。
func TestQuotedRedirectAndDeviceFamilyMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		// —— 设备族放行（正例） ——
		{"引号外真重定向+/dev/null 放行", `echo x >/dev/null && echo ok`, DecisionAllow, ""},
		{"stderr 别名 2>/dev/stderr", `cmd1 2>/dev/stderr`, DecisionAllow, ""},
		{"stdout 别名 >/dev/stdout", `cmd1 >/dev/stdout`, DecisionAllow, ""},
		{"终端 >/dev/tty", `cmd1 >/dev/tty`, DecisionAllow, ""},
		{"fd 复制 2>/dev/fd/2", `cmd1 2>/dev/fd/2`, DecisionAllow, ""},
		{"fd 复制多位数字 >/dev/fd/33", `cmd1 >/dev/fd/33`, DecisionAllow, ""},
		// —— 重定向操作符全族 × 空设备（2026-10-30：1>、&>、>|、<>、n>、{fd}>
		//     都是同一语义目标的变体，空设备族一律放行） ——
		{"显式 fd 1 到空设备", `echo x 1>/dev/null`, DecisionAllow, ""},
		{"多位 fd 数字到空设备", `echo x 12>/dev/null`, DecisionAllow, ""},
		{"追加重定向到空设备", `echo x 2>>/dev/null`, DecisionAllow, ""},
		{"合并流 &> 到空设备", `echo x &>/dev/null`, DecisionAllow, ""},
		{"合并流追加 &>> 到空设备", `echo x &>>/dev/null`, DecisionAllow, ""},
		{"noclobber >| 到空设备", `echo x >|/dev/null`, DecisionAllow, ""},
		{"读写打开 <> 到空设备", `echo x <>/dev/null`, DecisionAllow, ""},
		{"bash 动态 fd {fd}> 到空设备", `exec {fd}>/dev/null`, DecisionAllow, ""},
		{"写族真项目外目标仍 deny", `echo x &>/e/out/x.log`, DecisionAsk, "R-write"},
		{"noclobber 真项目外目标仍 deny", `echo x >|/e/out/x.log`, DecisionAsk, "R-write"},
		{"MSYS 裸形态 dev/stderr", `cmd1 2>dev/stderr`, DecisionAllow, ""},
		{"tee 写端参数同白名单", `cmd1 | tee /dev/stderr`, DecisionAllow, ""},
		// —— 引号段操作符放行（正例：单引号字面面，bash 永不展开） ——
		{"单引号 > 是字面参数", `grep '>' README.md`, DecisionAllow, ""},
		{"powershell 单引号内 2> $null", `powershell -Command 'gci 2> $null'`, DecisionAllow, ""},
		{"引号散文含 > 放行", `echo 'a > b'`, DecisionAllow, ""},
		{"引号目标仍被真操作符消费", `echo x > '/e/f name'`, DecisionAsk, "R-write"},
		// 双引号 >：非解释器头（grep/echo 等）是字面参数不再当操作符
		// （2026-11-23 三版；原「一律 live」把 grep 模式串里的箭头判成写目标）。
		{"双引号 > 非解释器头是字面参数", `grep ">" README.md`, DecisionAllow, ""},

		// —— 红线反例：设备白名单不外扩，未知 /dev 目标升格 deny（2026-11-24
		// 用户拍板「没写明白的全拒，写明白的才弹提示」——不再弹批准窗）
		{"/dev/ 前缀整体不放开", `echo x > /dev/newfile`, DecisionDeny, "R-write"},
		{"/dev/fd/ 穿越形态不放行", `echo x > /dev/fd/../newfile`, DecisionDeny, "R-write"},
		{"/dev/fd/ 空尾巴不放行", `echo x > /dev/fd/`, DecisionDeny, "R-write"},
		{"项目外重定向仍拒", `echo x > /etc/hosts.bak`, DecisionAsk, "R-write"},
		// —— 红线反例：引号外真操作符/未展开变量防线不放松；解释器脚本实参
		// 内的 > 仍按操作符判定（bash 自身双引号内 > 是字面文本=allow） ——
		{"双引号内 > 非解释器头是字面参数", `echo "a > /etc/hosts.bak"`, DecisionAllow, ""},
		{"powershell 双引号内 2> $null 变量展开面 deny", `powershell -Command "gci 2> $null"`, DecisionDeny, "R-write"},
		{"裸 2> $null 未展开变量 deny", `cmd1 2> $null`, DecisionDeny, "R-write"},
		{"taskkill 通杀仍 deny", `taskkill //F //IM zb.exe`, DecisionDeny, "R-taskkill"},
		{"python -c 多行仍 deny", "python -c \"x\ny\"", DecisionDeny, "R-pyc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
		})
	}
}

// TestDQuoteSubstitutionMatrix 双引号跨度内 $()/反引号子命令的写目标精确
// 提取（2026-10-13 Mac 高频误报根因：跨度整段合并成单 token 后，首个 >
// 的写目标被后续子命令文本污染——`"x $(cat f 2>/dev/null | grep y)"` 的
// 目标被解析成 `/dev/null | grep y` 归项目外误 ask）。修复语义（二版
// Option 8）：token 流保持 HEAD 原样，redirectTargets 屏蔽子命令 region
// 定位外层操作符、region 内层分词递归提目标；allow 组=子命令写法不再
// 污染；ask 组=红线反例，真项目外目标一个不丢。
func TestDQuoteSubstitutionMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		// —— allow：双引号跨度内 $() 子命令（误报族，递归后目标精确） ——
		{"最小复现 空设备+管道后续不污染目标", `echo "x $(cat f 2>/dev/null | grep y)"`, DecisionAllow, ""},
		{"Mac 原文形态 循环内嵌套引号", `for f in a b; do echo "== $f: $(tail -3 ${f}.log 2>/dev/null | grep -Eo '(PASS|FAIL)' | tr '\n' ' ')"; done`, DecisionAllow, ""},
		{"空设备目标无后续", `echo "x $(cmd 2>/dev/null)"`, DecisionAllow, ""},
		{"子区段 ; 分隔", `echo "a $(cmd1 2>/dev/null; echo b)"`, DecisionAllow, ""},
		{"子区段 && 分隔", `echo "a $(cmd1 2>/dev/null && echo b)"`, DecisionAllow, ""},
		{"独立 > 空设备目标", `echo "x $(cmd > /dev/null)"`, DecisionAllow, ""},
		{"子区引号段内 | 不误拆", `echo "x $(grep -E '(a|b)' f 2>/dev/null)"`, DecisionAllow, ""},
		{"嵌套 $()", `echo "x $(cat $(find . -name q 2>/dev/null) | wc -l)"`, DecisionAllow, ""},
		{"单引号内 $() 字面不递归", `echo '$(cmd > /e/out/f)'`, DecisionAllow, ""},
		{"反引号形态同权递归", "echo \"x \x60cat f 2>/dev/null | grep y\x60\"", DecisionAllow, ""},
		// —— deny：红线反例，子命令内真项目外写目标不丢（deny 化后直接拒绝） ——
		{"子命令内真项目外目标仍拒", `echo "x $(cmd > /e/out/f)"`, DecisionAsk, "R-write"},
		{"子命令内目标后接管道仍拒", `echo "x $(cmd > /e/out/f | cat)"`, DecisionAsk, "R-write"},
		{"空设备后跟真目标仍拒", `echo "x $(cmd2 2>/dev/null > /e/out/f)"`, DecisionAsk, "R-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
		})
	}
}

// TestRedirectRegionParityMatrix 二版（Option 8）返工矩阵（2026-10-13）：
// 一版「引号跨度内递归分词」把引号内一个 shell 词拆成多 token，引入 P0
// deny 绕过（`echo x > "$(pwd)/src/main.go"` HEAD rc=2 deny → 一版 allow）
// 与 P1 新误报（rm/cp/tee 参数被拆词 → ask）。二版 token 流回到 HEAD 逐
// 字节一致（结构性消除拆词回归），region 感知只在 redirectTargets 内生效。
// 本矩阵锁定：P0/P1 与 HEAD 逐例一致（HEAD 实测值经 tmp/verify5-zb.exe
// 复核）、同族误报的修复方向不丢、畸形/深嵌套实测稳定值。
func TestRedirectRegionParityMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	deep := "echo \"x " + strings.Repeat("$(a ", 20) + "2>/dev/null" + strings.Repeat(")", 20) + "\""
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		// —— P0：引号内 $() 整词目标不丢 deny（HEAD rc=2 实测复核；一版回归点） ——
		{"P0 整词目标 .go 后缀仍 deny", `echo x > "$(pwd)/src/main.go"`, DecisionDeny, "R-redirect-src"},
		{"P0 裸词目标 .go 后缀仍 deny", `echo x > "$(cmd).go"`, DecisionDeny, "R-redirect-src"},
		// —— P1：rm/cp/tee 参数抽取=整词（HEAD allow 实测复核；一版回归点） ——
		{"P1 rm 引号内 $() 目标 allow", `rm -f "$(pwd)/build/x.log"`, DecisionAllow, ""},
		{"P1 cp 引号内 $() 目标 allow", `cp a "$(pwd)/out.txt"`, DecisionAllow, ""},
		{"P1 tee 引号内 $() 目标 allow", `tee "$(pwd)/out.log"`, DecisionAllow, ""},
		// —— 段拆分的 rm 照判（reviewer 修正版） ——
		{"引号外段真 rm 项目外照 ask", `echo "a $(x 2>/dev/null)"; rm -f /e/out/f2`, DecisionAsk, "R-del"},
		// 全引号版：rm 是 echo 的字面参数（bash 不执行 rm），region 屏蔽后
		// 外层无操作符、内层空设备归零 → allow（HEAD 因目标污染误 ask，属
		// 同族误报的修复方向，reviewer 拍板语义=allow）
		{"全引号 rm 是字面参数 allow", `echo "a $(x 2>/dev/null); rm -f /e/out/f2"`, DecisionAllow, ""},
		// —— 畸形/深嵌套：实测稳定值锁定 ——
		// 未配对单引号：bash 语法错误实际不执行；二版 closeSubst 引号配平
		// 越界 → region 取到跨度末、内层 '...' 字面段不置 live → allow
		// （有意 fail-open；HEAD 会把区域末的 > 当外层操作符判 ask）
		{"未配对引号畸形 fail-open allow", `echo "x $(cmd 'y) > /e/out/f"`, DecisionAllow, ""},
		// 深嵌套 20 层超 maxSubstDepth(16)：超限退化为 HEAD 保守路径（不屏蔽
		// 不递归），不 hang（验证命令附 -timeout 10s），实测稳定 allow
		{"深嵌套 20 层不 hang allow", deep, DecisionAllow, ""},
		// —— A：region 目标干净化后 deny 面收紧（2026-10-13 reviewer v2
		//     复审补锁：HEAD 因污染文本走 ask，v2 按真实目标判定=更准） ——
		{"A1 region 内相对 .go 真目标 deny", `echo "x $(cmd 2>/dev/null > out.go)"`, DecisionDeny, "R-redirect-src"},
		{"A2 region 内首段变量目标升格 deny", `echo "x $(cmd > $OUT/x)"`, DecisionDeny, "R-write"},
		// —— B：flag 值内 region 不再被 flag fail-open 掩盖（HEAD 因 head
		//     以 - 开头走 flag 簇跳过=漏拦方向；region 提取在 head 判定前） ——
		{"B1 flag 值内 region 真目标仍拒", `foo --opt="$(a > /e/f)"`, DecisionAsk, "R-write"},
		// —— C：未闭合/不平衡 region 吃到底=有意 fail-open（bash 语法错误
		//     实际不执行；region 屏蔽覆盖 token 余量致外层 > 不可见，与已
		//     锁定「未配对引号畸形」例同族） ——
		{"C1 未闭合 region fail-open allow", `echo "x $(cmd 2>/dev/null | grep y"`, DecisionAllow, ""},
		{"C2 未闭合 region+余量 fail-open allow", `echo "x $(a >" /e/out/f`, DecisionAllow, ""},
		{"C3 引号内不平衡 region fail-open allow", `echo "a '$(x ( y)' > /e/f"`, DecisionAllow, ""},
		// —— D：引号内箭头+尾空格切出纯空白目标（2026-10-19 实测误报） ——
		// 双引号段 > 保持 live（PowerShell 变量展开面保守方向），`"a-> "`
		// 切出 [> + 空格] → 目标纯空白；修复前被当项目外路径弹 ask
		// （原始事故：`grep -E "error|-> "` 的 MSBuild 构建命令必误报）。
		{"D1 引号内箭头尾空格 allow", `echo x | grep -E "error|-> "`, DecisionAllow, ""},
		{"D2 引号内箭头无尾空格 allow", `echo x | grep -E "a->"`, DecisionAllow, ""},
		{"D3 纯空白目标不吞后续真写目标", `echo a-> x > /e/out/f`, DecisionAsk, "R-write"},
		// —— E：2026-11-23 三版精度收口（用户实测误报 + `->` 真重定向） ——
		{"E1 用户实测构建命令 allow", `cd /f/work/myproj/app && cmake --build build --config Release --target app_tests 2>&1 | grep -E "error|vcxproj -> F:" | tail -8`, DecisionAllow, ""},
		{"E2 引号内箭头+裸盘符 allow", `grep -E "a -> F:" file.txt`, DecisionAllow, ""},
		{"E3 裸 -> 是真重定向", `grep -E error -> /e/out/f`, DecisionAsk, "R-write"},
		{"E4 解释器实参内真重定向仍拦", `bash -c 'echo x > /e/out/f'`, DecisionAsk, "R-write"},
		{"E5 powershell 变量展开面仍拦", `powershell -Command "gci 2> $null"`, DecisionDeny, "R-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
		})
	}
}

// TestVarAnchoredPrefixMatrix R1 变量锚定前缀判定矩阵（2026-09-18 用户
// 拍板，推翻 #180「项目根前缀+$VAR 恒 unverifiable」保守项）：锚定前缀=
// 首个未知变量前的字面子串，相对按 cwd 归一（复用 normalize）；锚定可判定
// 即整个目标归属可判定。判定表=task/2026-09-16-zb-guard变量提示与kb排序
// 与弹窗动画.md「反馈轮 R1」七行，另覆盖 Windows 形态（UNC/盘符相对/
// 正反斜杠）与 Write/Edit 面。
func TestVarAnchoredPrefixMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`}}
	cases := []struct {
		name      string
		tool      string
		command   string
		filePath  string
		want      Decision
		wantRule  string
		wantPaths []string // 非空时逐元素比对 Verdict.Paths（留痕审计面）
		reasonHas []string
		reasonNot []string
	}{
		// —— 判定表 1：相对路径首段字面 → cwd（项目根）子树 → allow 留痕 ——
		{"用户实例：中缀目录字面+尾缀变量", "Bash", `echo x > tmp/printsim/obs_$f.txt`, "", DecisionAllow, "R-write",
			[]string{"tmp/printsim/obs_$f.txt"}, nil, nil},
		{"裸相对首段字面同面", "Bash", `touch x_$f`, "", DecisionAllow, "R-write",
			[]string{"x_$f"}, nil, nil},
		{"./ 前缀与裸相对同为相对", "Bash", `tee ./y_$f.log`, "", DecisionAllow, "R-write",
			[]string{"./y_$f.log"}, nil, nil},
		// —— 判定表 2：首段字面在项目内（绝对形态）→ allow 留痕 ——
		{"绝对项目内前缀 Write 面", "Write", "", `F:\proj\x_$f.txt`, DecisionAllow, "R-write",
			[]string{`F:\proj\x_$f.txt`}, nil, nil},
		{"绝对项目内前缀+中缀目录变量 Edit 面", "Edit", "", "F:/proj/sub/$f/y.txt", DecisionAllow, "R-write",
			[]string{"F:/proj/sub/$f/y.txt"}, nil, nil},
		{"项目内反斜杠绝对前缀", "Bash", `touch F:\proj\sub\x_$f.txt`, "", DecisionAllow, "R-write",
			[]string{`F:\proj\sub\x_$f.txt`}, nil, nil},
		// —— 判定表 3：首段即变量（锚定前缀空）→ 升格 deny+全路径展开指引 ——
		{"首段变量 cp 目标 deny", "Bash", `cp a $MYDATA/x`, "", DecisionDeny, "R-write",
			[]string{"$MYDATA/x"}, []string{"$MYDATA", "全路径展开", "tmp/..."}, nil},
		{"首段花括号变量 Write 面 deny", "Write", "", "${D}/y", DecisionDeny, "R-write",
			[]string{"${D}/y"}, []string{"${D}", "全路径展开"}, nil},
		// —— 判定表 4：锚定前缀=项目外普通区域 → 常规拒绝（2026-10-21 deny 化） ——
		{"锚定项目外 mv 常规 deny", "Bash", `mv F:/proj/a /e/dst-$ts`, "", DecisionAsk, "R-write",
			[]string{"/e/dst-$ts"}, []string{"写入目标在项目外"}, []string{"无法静态核验", "全路径展开"}},
		{"盘符形态锚定项目外删除 ask", "Bash", `rm -rf F:/other/$a`, "", DecisionAsk, "R-del",
			[]string{"F:/other/$a"}, []string{"项目外文件删除"}, []string{"无法静态核验"}},
		// —— 判定表 5：锚定前缀命中 allow_paths 白名单 → allow 留痕 ——
		{"锚定白名单 touch allow 留痕", "Bash", `touch E:\.zcode_tool\x-$n`, "", DecisionAllow, "R-write",
			[]string{`E:\.zcode_tool\x-$n`}, nil, nil},
		// —— 判定表 6：锚定前缀命中 TEMP/tempDirs → allow 留痕 ——
		{"锚定 TEMP 字面前缀 allow", "Bash", `touch "C:\Users\u\AppData\Local\Temp\o_$n"`, "", DecisionAllow, "R-write",
			[]string{`C:\Users\u\AppData\Local\Temp\o_$n`}, nil, nil},
		{"已知 $TMP 前缀+尾缀变量 allow", "Bash", `touch $TMP/log-$n`, "", DecisionAllow, "R-write",
			[]string{"$TMP/log-$n"}, nil, nil},
		// —— 判定表 7：锚定前缀命中保护名单 → 既有从严规则（ask+标注） ——
		{"锚定保护名单从严 ask+标注", "Bash", `rm -rf E:\.zcode_data\d-$n`, "", DecisionAsk, "R-del",
			[]string{`E:\.zcode_data\d-$n`}, []string{"项目外文件删除", "保护名单"}, []string{"无法静态核验"}},
		// —— Windows 形态：UNC 正斜杠=绝对锚定；反斜杠 UNC 批次 D 起按
		//    「明确项目外绝对路径」处理（normalize 增 isUNCPath 分支，原按
		//    cwd 相对折算=项目内假象放行，是本次修复的缺陷本体） ——
		{"UNC 正斜杠前缀=绝对锚定项目外 deny", "Write", "", `//server/share/out-$f`, DecisionAsk, "R-write",
			[]string{`//server/share/out-$f`}, []string{"写入目标在项目外"}, []string{"无法静态核验"}},
		{"UNC 反斜杠形态=项目外（批次 D 修复）", "Write", "", `\\server\share\out-$f`, DecisionAsk, "R-write",
			[]string{`\\server\share\out-$f`}, []string{"写入目标在项目外"}, []string{"无法静态核验"}},
		{"盘符相对形态按现状归一 deny", "Bash", `touch F:rel-$n/x`, "", DecisionAsk, "R-write",
			[]string{"F:rel-$n/x"}, nil, []string{"无法静态核验"}},
		// —— 同段混合：仅违规目标进 ask Paths（锚定豁免目标不混入） ——
		{"同段混合仅违规进 Paths", "Bash", `rm -rf F:/proj/a /e/other/$x`, "", DecisionAsk, "R-del",
			[]string{"/e/other/$x"}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.command == "" && tc.filePath == "" {
				t.Fatal("command/file_path 其一必填")
			}
			v := Analyze(tc.tool, tc.command, tc.filePath, cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("decision=%v want %v（rule=%s reason=%q）", v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("rule=%q want %q", v.Rule, tc.wantRule)
			}
			if tc.wantPaths != nil {
				if len(v.Paths) != len(tc.wantPaths) {
					t.Fatalf("Paths=%v want %v", v.Paths, tc.wantPaths)
				}
				for i := range tc.wantPaths {
					if v.Paths[i] != tc.wantPaths[i] {
						t.Fatalf("Paths[%d]=%q want %q（全量 %v）", i, v.Paths[i], tc.wantPaths[i], v.Paths)
					}
				}
			}
			for _, sub := range tc.reasonHas {
				if !strings.Contains(v.Reason, sub) {
					t.Fatalf("理由缺子串 %q：%q", sub, v.Reason)
				}
			}
			for _, sub := range tc.reasonNot {
				if strings.Contains(v.Reason, sub) {
					t.Fatalf("理由不得含子串 %q：%q", sub, v.Reason)
				}
			}
		})
	}
}

// 长路径前缀的分隔符混写（2026-12-16 tester 第六轮复现）：`\\?/`、`\/?\`
// 与标准 `\\?\` 指向同一个文件，判定必须一致——原实现只认同种分隔符，混写
// 剥不掉，`?` 被当通配符截断后折进 cwd，写项目外被放行。
func TestStripWinLongPrefixMixedSeparators(t *testing.T) {
	cases := []struct{ in, want string }{
		{`\\?\F:\x`, `F:\x`},
		{`//?/F:/x`, `F:/x`},
		{`\\?/F:\x`, `F:\x`},
		{`\/?\F:\x`, `F:\x`},
		{`\/?/F:/x`, `F:/x`},
		{`/\?\F:\x`, `F:\x`},
		{`//?\F:\x`, `F:\x`},
		{`\\?\UNC\nas\share\x`, `\\nas\share\x`},
		{`\\?/UNC/nas/share/x`, `\\nas/share/x`},
		{`\/?\UNC\nas\share\x`, `\\nas\share\x`},
		{`\\?\`, `\\?\`},         // 只有前缀没有后续：不够长，不动
		{`\\.\C:\x`, `\\.\C:\x`}, // 设备命名空间不归这里
		{`F:\x`, `F:\x`},         // 无前缀原样
		{`sub\\?\a`, `sub\\?\a`}, // 前缀不在开头
		{`\\?\x`, `x`},           // 刚好够长
	}
	for _, tc := range cases {
		if got := stripWinLongPrefix(tc.in); got != tc.want {
			t.Errorf("stripWinLongPrefix(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

// 混写前缀与「两个分隔符起头」形态的最终判定：项目外一律 ask、项目内 allow；
// bash 转义后的单个 `\*` 仍是 cwd 相对（不受新规则影响）。
func TestAnalyzeLongPrefixMixedSeparators(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{}
	cases := []struct {
		name     string
		tool     string
		command  string
		filePath string
		want     Decision
	}{
		{"标准前缀写项目外 ask", "Write", "", `\\?\F:\other\out.txt`, DecisionAsk},
		{"混写前缀写项目外 ask", "Write", "", `\\?/F:\other\out.txt`, DecisionAsk},
		{"混写前缀斜杠起头写项目外 ask", "Write", "", `\/?/F:/other/out.txt`, DecisionAsk},
		{"标准前缀写项目内 allow", "Write", "", `\\?\F:\proj\in.txt`, DecisionAllow},
		{"混写前缀写项目内 allow", "Write", "", `\\?/F:\proj\in.txt`, DecisionAllow},
		{"混写前缀斜杠起头写项目内 allow", "Write", "", `/\?/F:/proj/in.txt`, DecisionAllow},
		{"混写前缀 UNC 写网络路径 ask", "Write", "", `\\?/UNC/nas/share/out.txt`, DecisionAsk},
		{"混写 UNC 起头 ask", "Write", "", `\/server\share\out.txt`, DecisionAsk},
		{"混写设备命名空间 ask", "Write", "", `\\/.\C:\other\out.txt`, DecisionAsk},
		{"命令面混写前缀带通配 ask", "Bash", `rm -f '\\?/F:/other/x*'`, "", DecisionAsk},
		{"命令面混写前缀 ask", "Bash", `rm -f '\/?/F:/other/x'`, "", DecisionAsk},
		{"命令面两个分隔符起头带通配 ask", "Bash", `rm -f '\\*\x'`, "", DecisionAsk},
		{"命令面转义星号仍项目内 allow", "Bash", `rm -f \*`, "", DecisionAllow},
		{"命令面项目内通配仍 allow", "Bash", `rm -f *.tmp`, "", DecisionAllow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, tc.command, tc.filePath, cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("decision=%v want %v（rule=%s reason=%q）", v.Decision, tc.want, v.Rule, v.Reason)
			}
		})
	}
}

// 盘根相对路径（`\code\x`：不带盘符、单个反斜杠起头）：Windows 语义是当前盘
// 盘根下（F:\code\x），不是 cwd 相对——按 cwd 相对折算等于「项目内」假象
// （2026-12-16 探测：Write 面写项目外被放行）。基准不是盘符形态时不动。
func TestAnalyzeDriveRootRelative(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{}
	cases := []struct {
		name     string
		tool     string
		command  string
		filePath string
		want     Decision
	}{
		{"盘根相对写项目外 ask", "Write", "", `\other\out.txt`, DecisionAsk},
		{"盘根相对写项目内 allow", "Write", "", `\proj\in.txt`, DecisionAllow},
		{"正斜杠盘根相对写项目外 ask", "Write", "", `/other/out.txt`, DecisionAsk},
		{"命令面引号里的盘根相对写项目外 ask", "Bash", `rm -f '\other\x'`, "", DecisionAsk},
		{"命令面引号里的盘根相对写项目内 allow", "Bash", `rm -f '\proj\x'`, "", DecisionAllow},
		{"命令面裸词盘根相对写项目外 ask", "Bash", `rm -f \other\x`, "", DecisionAsk},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, tc.command, tc.filePath, cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("decision=%v want %v（rule=%s reason=%q）", v.Decision, tc.want, v.Rule, v.Reason)
			}
		})
	}
	// 基准不是盘符形态（POSIX）：`\` 是普通文件名字符，仍按相对路径处理
	n := newNormalizer(`/home/u/p`, nil)
	if got, want := n.normalize(`\code\x`), cleanJoin(n.cwd, `\code\x`); got != want {
		t.Fatalf("POSIX 基准下 normalize=%q want %q", got, want)
	}
	// 基准是盘符形态：挂到该盘盘根下；显示形态与判定一致
	if got, want := newNormalizer(`F:\proj\sub`, nil).normalize(`\code\x`), `f:/code/x`; got != want {
		t.Fatalf("normalize(`\\code\\x`)=%q want %q", got, want)
	}
	if got, want := displayForm(`\code\x`, `F:\proj`), `f:/code/x`; got != want {
		t.Fatalf("displayForm=%q want %q", got, want)
	}
}

// 锚点根与余段必须整体清理（tester 第七轮）：余段单独清理会吃掉开头的 ../，
// `$TMP/../x` 被当成 `$TMP/x` 落回临时目录白名单，借 $TMP/../../.. 够得到
// 用户主目录。
func TestJoinRestKeepsParentEscape(t *testing.T) {
	cases := []struct{ base, rest, want string }{
		{`c:/t`, `/x`, `c:/t/x`},
		{`c:/t`, ``, `c:/t`},
		{`c:/t`, `/../x`, `c:/x`},
		{`c:/t`, `\..\x`, `c:/x`},
		{`c:/t`, `/a/../../x`, `c:/x`},
		{`c:/t/sub`, `/../../x`, `c:/x`},
		{tempMark, `/x`, tempMark + "/x"},
		{tempMark, `/../x`, `x`},
	}
	for _, tc := range cases {
		if got := joinRest(tc.base, tc.rest); got != tc.want {
			t.Errorf("joinRest(%q,%q)=%q want %q", tc.base, tc.rest, got, tc.want)
		}
	}
	temps := []string{`C:\Users\u\AppData\Local\Temp`}
	n := newNormalizer(`F:\proj`, temps)
	for in, want := range map[string]string{
		"$TMP/x":            `c:/users/u/appdata/local/temp/x`,
		"$TMP/../x":         `c:/users/u/appdata/local/x`,
		"$TMP/a/../../x":    `c:/users/u/appdata/local/x`,
		"/tmp/../x":         `c:/users/u/appdata/local/x`,
		"${TMP}/../../../x": `c:/users/u/x`,
	} {
		if got := n.normalize(in); got != want {
			t.Errorf("normalize(%q)=%q want %q", in, got, want)
		}
	}
}

// tester 第七轮结论的修复面：前缀叠层剥净、单个反斜杠起头含通配符按盘根
// 相对、Write 面不按 Git Bash 语义解读以 / 起头的路径、$TMP/../ 不再落回
// 临时目录白名单。
func TestAnalyzeRound7Findings(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{}
	cases := []struct {
		name     string
		tool     string
		command  string
		filePath string
		want     Decision
	}{
		{"前缀真叠层写项目内 allow（上轮误拦）", "Write", "", `\\?\\\?\F:\proj\in.txt`, DecisionAllow},
		{"前缀真叠层写项目外 ask", "Write", "", `\\?\\\?\F:\other\out.txt`, DecisionAsk},
		{"前缀假叠层写项目外 ask", "Write", "", `\\?\\?\F:\other\out.txt`, DecisionAsk},
		{"Write 反斜杠问号（盘根）ask", "Write", "", `\?x`, DecisionAsk},
		{"Write 反斜杠星号（盘根通配）ask", "Write", "", `\*`, DecisionAsk},
		{"Write 纯前缀加星 ask", "Write", "", `\\?\*`, DecisionAsk},
		{"Write 裸星号仍项目内 allow", "Write", "", `*.tmp`, DecisionAllow},
		{"Bash 单引号反斜杠星号 ask", "Bash", `rm -f '\*'`, "", DecisionAsk},
		{"Bash 裸词转义星号仍 allow", "Bash", `rm -f \*`, "", DecisionAllow},
		{"Write 斜杠盘符写法不按 Git Bash 解读 ask", "Write", "", `/f/proj/x`, DecisionAsk},
		{"Write 斜杠 tmp 写法不按临时目录解读 ask", "Write", "", `/tmp/x`, DecisionAsk},
		{"Write 变量形态临时目录仍 allow", "Write", "", `$TMP/x`, DecisionAllow},
		{"Write UNC 不受影响 ask", "Write", "", `//server/share/x`, DecisionAsk},
		{"Bash 斜杠盘符写法仍按 Git Bash 解读 allow", "Bash", `rm -f '/f/proj/x'`, "", DecisionAllow},
		{"Bash 临时目录内 allow", "Bash", `rm -rf $TMP/x`, "", DecisionAllow},
		{"Bash 临时目录向上逃逸 ask", "Bash", `rm -rf $TMP/../x`, "", DecisionAsk},
		{"Bash 临时目录向上逃逸三级 ask", "Bash", `rm -rf $TMP/../../../x`, "", DecisionAsk},
		{"Bash MSYS tmp 向上逃逸 ask", "Bash", `rm -rf /tmp/../x`, "", DecisionAsk},
		{"Bash 临时目录加未知变量尾段仍 allow（锚定归属不变）", "Bash", `rm -rf $TMP/$X/y`, "", DecisionAllow},
		{"Bash 临时目录先向上再接变量 ask", "Bash", `rm -rf $TMP/../$X`, "", DecisionAsk},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, tc.command, tc.filePath, cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("decision=%v want %v（rule=%s reason=%q）", v.Decision, tc.want, v.Rule, v.Reason)
			}
		})
	}
}

// 2026-12-16 用户拍板收紧：锚定放行只保护「变量只替换自己那一段」的写法；
// 首个未知变量之后还有字面向上一级的，不再沿用锚定归属，按项目外提示需批准。
func TestAnalyzeVarTailDotDot(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{}
	cases := []struct {
		name    string
		command string
		want    Decision
	}{
		{"临时目录加未知变量再向上两级 ask", `rm -rf $TMP/$X/../../y`, DecisionAsk},
		{"临时目录花括号未知变量再向上 ask", `rm -rf $TMP/${X}/../y`, DecisionAsk},
		{"临时目录加未知变量后只写向上一级 ask", `rm -rf $TMP/$X/..`, DecisionAsk},
		{"临时目录加未知变量尾段不带向上一级仍 allow", `rm -rf $TMP/$X/y`, DecisionAllow},
		{"临时目录内不带变量仍 allow", `rm -rf $TMP/x`, DecisionAllow},
		{"临时目录向上一级不带未知变量仍 ask", `rm -rf $TMP/../x`, DecisionAsk},
		{"变量值里的点号文件名不误伤 allow", `rm -rf $TMP/$X/..hidden`, DecisionAllow},
		{"项目内加未知变量再向上逃出项目 ask", `rm -rf tmp/$X/../../y`, DecisionAsk},
		{"项目内加未知变量不向上仍 allow", `rm -rf tmp/$X/y`, DecisionAllow},
		{"变量名后紧贴向上一级 ask", `rm -rf $TMP/$X../y`, DecisionAsk},
		{"花括号变量名后紧贴向上一级 ask", `rm -rf $TMP/${X}../y`, DecisionAsk},
		{"复制目标变量名后紧贴向上一级 ask", `cp a.txt $TMP/$X..`, DecisionAsk},
		{"变量名后两个点属文件名一部分仍 allow", `rm -rf $TMP/$X..y`, DecisionAllow},
		{"花括号体内变量名后紧贴向上一级 ask", `rm -rf $TMP/${X/../..}/y`, DecisionAsk},
		{"花括号体内不向上仍 allow", `rm -rf $TMP/${X}/y`, DecisionAllow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("decision=%v want %v（rule=%s reason=%q）", v.Decision, tc.want, v.Rule, v.Reason)
			}
		})
	}
}

// 2026-12-17 评审缺陷 2 补档：连续未知变量段（连写/分隔符分隔/花括号连写）
// 紧贴字面向上一级，此前只剥一个变量漏判；单变量既有口径与普通文件名不回退。
func TestAnalyzeVarTailDotDotMultiVar(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{}
	cases := []struct {
		name    string
		command string
		want    Decision
	}{
		{"连续未知变量连写紧贴向上一级 ask", `rm -rf $TMP/$X$Y../y`, DecisionAsk},
		{"分隔符分隔连续未知变量紧贴向上一级 ask", `rm -rf $TMP/$X/$Y../y`, DecisionAsk},
		{"花括号连续未知变量紧贴向上一级 ask", `rm -rf $TMP/${X}${Y}../y`, DecisionAsk},
		{"同形单变量紧贴向上一级不回退 ask", `rm -rf $TMP/$X../y`, DecisionAsk},
		{"花括号单变量紧贴向上一级不回退 ask", `rm -rf $TMP/${X}../y`, DecisionAsk},
		{"连续未知变量普通文件名仍 allow", `rm -rf $TMP/$X/$Y/z`, DecisionAllow},
		{"连续未知变量连写普通文件名仍 allow", `rm -rf $TMP/$X$Y/z`, DecisionAllow},
		{"单变量两个点属文件名一部分仍 allow", `rm -rf $TMP/$X..y`, DecisionAllow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("decision=%v want %v（rule=%s reason=%q）", v.Decision, tc.want, v.Rule, v.Reason)
			}
		})
	}
}

func TestAnalyzeTempDirsEmptyFallback(t *testing.T) {
	t.Setenv("TEMP", "")
	t.Setenv("TMP", "")
	t.Setenv("USERPROFILE", `C:\Users\u`)
	root, cwd := `F:\proj`, `F:\proj`
	// env 无 TEMP：/tmp 与 $TMP 形态仍按临时区放行（fail-open 方向）。
	if v := Analyze("Bash", `rm -rf /tmp/junk`, "", cwd, root, nil, nil, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("/tmp 应放行（%q）", v.Reason)
	}
	if v := Analyze("Bash", `rm -rf $TMP/junk`, "", cwd, root, nil, nil, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("$TMP 应放行（%q）", v.Reason)
	}
	// 原生 Windows temp 路径在 tempDirs 空时不在白名单 → ask 保守。
	if v := Analyze("Bash", `rm -rf C:\Users\u\AppData\Local\Temp\x`, "", cwd, root, nil, nil, RulesFile{}); v.Decision != DecisionAsk {
		t.Fatal("tempDirs 空+原生形态应保守 ask")
	}
}

func TestAnalyzeReasonBounded(t *testing.T) {
	root, cwd, temps, _ := guardEnv(t)
	// 大量违规路径：ask Reason 不得超 4000 rune。
	var b strings.Builder
	b.WriteString("rm")
	for i := 0; i < 300; i++ {
		b.WriteString(` C:\Windows\very-long-path-segment-`)
	}
	v := Analyze("Bash", b.String(), "", cwd, root, temps, nil, RulesFile{})
	if v.Decision != DecisionAsk {
		t.Fatal("应 ask")
	}
	if got := len([]rune(v.Reason)); got > reasonMaxRunes {
		t.Fatalf("Reason %d rune 超上限 %d", got, reasonMaxRunes)
	}
}

// AskVerdict 契约：单行严格 JSON、三键精确、hookEventName 恒 "PreToolUse"、
// reason 超 4000 rune 截断。
func TestAskVerdictContract(t *testing.T) {
	out, ok := AskVerdict(`【zb 围栏】测试"引号"与\反斜杠`)
	if !ok {
		t.Fatal("AskVerdict 构造失败")
	}
	if strings.Contains(out, "\n") {
		t.Fatalf("ask JSON 必须单行：%q", out)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("ask JSON 非法：%v（%q）", err, out)
	}
	hs, _ := got["hookSpecificOutput"].(map[string]any)
	if hs == nil {
		t.Fatalf("缺 hookSpecificOutput：%q", out)
	}
	if hs["hookEventName"] != "PreToolUse" || hs["permissionDecision"] != "ask" {
		t.Fatalf("决策字段不符：%q", out)
	}
	if r, _ := hs["permissionDecisionReason"].(string); !strings.Contains(r, "【zb 围栏】") {
		t.Fatalf("reason 丢失：%q", out)
	}
	// 超长 reason 按 4000 rune 截断。
	long := strings.Repeat("围", 5000)
	out2, ok := AskVerdict(long)
	if !ok {
		t.Fatal("超长 reason 构造失败")
	}
	var got2 struct {
		HookSpecificOutput struct {
			Reason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out2), &got2); err != nil {
		t.Fatalf("超长 ask JSON 非法：%v", err)
	}
	if got := len([]rune(got2.HookSpecificOutput.Reason)); got != reasonMaxRunes {
		t.Fatalf("超长 reason 应截到 %d rune，得 %d", reasonMaxRunes, got)
	}
}

// IsInteractiveTool 契约：交互类工具（AskUserQuestion/ExitPlanMode/
// EnterPlanMode）必须命中——它们的 PreToolUse hook 不得输出 allow 决策，
// 否则 ZCode 会短路问答/批准 UI（AskUserQuestion handler 无 answers 直接
// 报错，2026-11-20 实证）。其余工具（含 mcp__ 前缀、大小写变体）不命中。
func TestIsInteractiveTool(t *testing.T) {
	yes := []string{"AskUserQuestion", "ExitPlanMode", "EnterPlanMode"}
	for _, name := range yes {
		if !IsInteractiveTool(name) {
			t.Errorf("%s 应判为交互类工具", name)
		}
	}
	no := []string{"Bash", "Write", "Edit", "Read", "Agent", "mcp__zb__run_script",
		"mcp__zb__grep", "mcp__zb__glob",
		"askuserquestion", "AskUserQuestionExtra", ""}
	for _, name := range no {
		if IsInteractiveTool(name) {
			t.Errorf("%q 不应判为交互类工具", name)
		}
	}
}

// RecordHit 契约：O_APPEND 单行 JSONL、字段齐、cmd 截 500 rune、nil paths
// 归一空数组、cwd 尾字段记原值、错误静默（fail-open）。
func TestRecordHit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "guard-hits.jsonl")
	RecordHit(p, "R-del", "ask", []string{"/e/x"}, "F:/proj", "rm /e/x", "/f/proj/sub", "s1", "F:/proj")
	RecordHit(p, "R-taskkill", "deny", nil, "F:/proj", strings.Repeat("a", 800), "F:\\proj", "s1", "F:/proj")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("应 2 行留痕，得 %d（%q）", len(lines), string(b))
	}
	if !strings.Contains(lines[1], `"paths":[]`) {
		t.Fatalf("nil paths 应输出空数组：%q", lines[1])
	}
	var rec hitRecord
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("留痕行非法 JSON：%v（%q）", err, lines[0])
	}
	if rec.Rule != "R-del" || rec.Action != "ask" || rec.Project != "F:/proj" {
		t.Fatalf("留痕字段不符：%+v", rec)
	}
	if len(rec.Paths) != 1 || rec.Paths[0] != "/e/x" {
		t.Fatalf("paths 不符：%v", rec.Paths)
	}
	if ts, err := time.Parse(time.RFC3339, rec.Ts); err != nil {
		t.Fatalf("ts 非 RFC3339：%q", rec.Ts)
	} else if ts.IsZero() {
		t.Fatal("ts 零值")
	}
	// T3：cwd 尾字段记入参原值（MSYS 形态原样保真，供误报溯源）。
	if rec.Cwd != "/f/proj/sub" {
		t.Fatalf("cwd 应记原值 /f/proj/sub：%q", rec.Cwd)
	}
	if i, j := strings.Index(lines[0], `"cmd":`), strings.Index(lines[0], `"cwd":`); i < 0 || j < i {
		t.Fatalf("cwd 字段必须尾加于 cmd 之后（serve 解析契约），cmd@%d cwd@%d", i, j)
	}
	var rec2 hitRecord
	if err := json.Unmarshal([]byte(lines[1]), &rec2); err != nil {
		t.Fatal(err)
	}
	if rec2.Action != "deny" || rec2.Paths == nil || len(rec2.Paths) != 0 {
		t.Fatalf("deny 行不符：%+v", rec2)
	}
	if got := len([]rune(rec2.Cmd)); got != hitCmdMaxRunes {
		t.Fatalf("cmd 应截到 %d rune，得 %d", hitCmdMaxRunes, got)
	}
	// fail-open：路径是目录（OpenFile 必败）与空路径均静默不 panic。
	RecordHit(t.TempDir(), "R-del", "ask", nil, "p", "c", "", "", "")
	RecordHit("", "R-del", "ask", nil, "p", "c", "", "", "")
}

func TestEnvTempDirsDedup(t *testing.T) {
	t.Setenv("TEMP", `C:\T`)
	t.Setenv("TMP", `c:\t`) // 同路径大小写变体应去重
	got := EnvTempDirs()
	if len(got) != 1 {
		t.Fatalf("大小写变体应去重为 1，得 %v", got)
	}
}

func TestProtectDirsRuntimeDerived(t *testing.T) {
	t.Setenv("USERPROFILE", `C:\Users\u`)
	t.Setenv("HOME", "")
	got := ProtectDirs(`E:\.zcode_data\db`)
	want := []string{`E:\.zcode_data`, `E:\.zcode_tool`, `C:\Users\u\.zcode`, `C:\Users\u\.agents`}
	if len(got) != len(want) {
		t.Fatalf("ProtectDirs=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ProtectDirs[%d]=%q want %q", i, got[i], want[i])
		}
	}
	if got := ProtectDirs(""); len(got) != 2 { // dataDir 空：仅 home 两项
		t.Fatalf("空 dataDir 应仅 home 两项，得 %v", got)
	}
}

// TestWritePathsDisplayForms 围栏文案路径显示归一化矩阵（2026-09-26 用户
// 反馈：ask 弹窗显示原始相对串 ../tmp/xxx 看不出实际指哪——判定面
// normalize 早已按 cwd 解析，本矩阵锁显示层 displayForm 逐形态产物）。
// 双形态契约：原始串保留行首（与命令对得上，既有 reasonHas 原始串断言
// 不破坏），解析出的归一化绝对形态跟在 ` → ` 之后；原样回退形态只显示
// 原始串。
func TestWritePathsDisplayForms(t *testing.T) {
	t.Setenv("USERPROFILE", `C:\Users\u`)
	t.Setenv("HOME", "")
	cwd := `F:\proj`
	cases := []struct {
		name string
		raw  string
		want string // displayForm 期望产物；""=应原样回退（d==raw 单形态）
	}{
		{"相对 .. 逃 cwd", "../tmp/x", "f:/tmp/x"},
		{"相对 ./", "./x", "f:/proj/x"},
		{"裸名", "x", "f:/proj/x"},
		{"MSYS 盘符挂载", "/e/x", "e:/x"},
		{"波浪号 home", "~/x", "c:/users/u/x"},
		{"Windows 盘符反斜杠", `C:\a\b`, "c:/a/b"},
		{"反斜杠混合 .. 折叠", `F:\proj\sub\..\y`, "f:/proj/y"},
		{"未知 $VAR 原样", "$WHO/x", ""},
		{"设备 null 原样", "/dev/null", ""},
		{"设备 stderr 原样", "/dev/stderr", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = tc.raw
			}
			if got := displayForm(tc.raw, cwd); got != want {
				t.Fatalf("displayForm(%q, %q)=%q want %q", tc.raw, cwd, got, want)
			}
			var b strings.Builder
			writePaths(&b, []string{tc.raw}, cwd)
			line := b.String()
			if tc.want == "" { // 单形态：只显示原始串
				if line != "\n  - "+tc.raw {
					t.Fatalf("writePaths 单形态=%q want %q", line, "\n  - "+tc.raw)
				}
				return
			}
			// 双形态：`raw → 归一化` 且原始串仍为行首前缀。
			if !strings.HasPrefix(line, "\n  - "+tc.raw+" → ") || !strings.HasSuffix(line, want) {
				t.Fatalf("writePaths 双形态=%q want 前缀 %q 后缀 %q", line, "\n  - "+tc.raw+" → ", want)
			}
		})
	}

	// deny 出口：reasonWriteDeny 经 h.cwd 解析相对目标（真实链路 pathHit
	// 构造点注入 a.cwd）。
	h := &ruleHit{paths: []string{"../tmp/x"}, cwd: cwd}
	if r := reasonWriteDeny(h); !strings.Contains(r, "../tmp/x → f:/tmp/x") {
		t.Fatalf("reasonWriteDeny 双形态缺失：%q", r)
	}

	// deny 组共用生效：reasonDelAsk 同走 writePaths，单点改全生效。
	dh := &ruleHit{paths: []string{"../keep.json"}, cwd: cwd}
	if r := reasonDelAsk(dh); !strings.Contains(r, "../keep.json → f:/keep.json") {
		t.Fatalf("reasonDelAsk 双形态缺失：%q", r)
	}

	// 端到端：Analyze 链路 deny 文案含归一化绝对路径（判定改为 deny 化，
	// 显示层不变；TestFalsePositiveFixes 的 D 组同命令仅断 decision，此处补
	// reason 断言）。
	root, ecwd, temps, protects := guardEnv(t)
	v := Analyze("Bash", `cp out.json ../pending/x.json`, "", ecwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionAsk {
		t.Fatalf("Analyze decision=%v want ask（2026-11-15 三策，reason=%q）", v.Decision, v.Reason)
	}
	if !strings.Contains(v.Reason, "../pending/x.json → f:/pending/x.json") {
		t.Fatalf("端到端 deny 文案缺双形态：%q", v.Reason)
	}
}

// TestCdChainAwareness cd 链感知矩阵（2026-10-21，guard-hits 10 月 ask 头部
// 误报：`cd build-ninja && ctest > ../tmp/x.log` 折返写回项目 tmp/，按会话
// cwd 折算 ../ 全错一层）。基准=段首 cd 链折叠出的生效目录；未知 $VAR/
// cd 无参/- 保守停止更新；括号段首 token 剥 "(" 前缀。49dbe5c 引号内箭头
// 回归已由 TestRedirectRegionParityMatrix D1/D2 锁定，不在此重复。
func TestCdChainAwareness(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		cwd      string
		command  string
		want     Decision
		wantRule string
	}{
		// —— 相对 cd 折叠：折返项目内放行（02:30 hidetest 真实样本） ——
		{"相对子目录 cd 后 ../ 折返项目内放行", cwd, `cd build-ninja && ctest > ../tmp/x.log`, DecisionAllow, ""},
		{"括号段 cd 后 ../ 折返项目内放行", cwd, `(cd tmp/m1verify && ctest > ../diag114/x.log)`, DecisionAllow, ""},
		{"连续相对 cd 折叠后项目内写", cwd, `cd build-ninja && cd .. && touch f.log`, DecisionAllow, ""},
		{"MSYS cwd 形态相对 cd 折叠", "/f/proj", `cd sub && touch x.log`, DecisionAllow, ""},
		// —— 折返出项目 deny（03:31 真实样本） ——
		{"绝对 cd 到项目根后 ../ 折返出项目", `F:\proj\build-ninja`, `cd F:/proj && ctest > ../tmp/x.log`, DecisionAsk, "R-write"},
		{"MSYS cd 项目外后相对写", cwd, `cd /e/out && touch f`, DecisionAsk, "R-write"},
		{"MSYS cd 项目内子目录放行", cwd, `cd /f/proj/sub && touch x.log`, DecisionAllow, ""},
		{"盘符 cd 项目外后相对写", cwd, `cd E:/out && touch f`, DecisionAsk, "R-write"},
		// —— 保守停止：不更新基准（按上一基准/会话 cwd 判定） ——
		{"未知 $VAR 前无 cd 项目内放行", cwd, `cd $U/x && touch f`, DecisionAllow, ""},
		{"未知 $VAR 停止更新保持原基准", cwd, `cd /e/out && cd $U/x && touch f`, DecisionAsk, "R-write"},
		{"cd 无参停止更新", cwd, `cd && touch f`, DecisionAllow, ""},
		{"cd - 停止更新", cwd, `cd /e/out && cd - && touch f`, DecisionAsk, "R-write"},
		// —— 无 cd 回归：行为不变（仅 deny 化档位） ——
		{"无 cd 相对写按会话 cwd 折算", cwd, `echo x > ../out.txt`, DecisionAsk, "R-write"},
		{"无 cd 项目内相对写放行", cwd, `echo x > tmp/out.txt`, DecisionAllow, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", tc.cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q, cwd=%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, tc.cwd, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
		})
	}
}

// TestWriteDenyExitAndText R-write deny 化出口与文案（2026-10-21）：项目外
// 写入直接拒绝（Bash/Write/Edit 三面），文案必含「不要因此停止」（会话不得
// 停在拒绝上）与白名单出口「zb rule allow add」；R-del 保持 ask；varHead
// 仍走全路径展开文案；protect 命中两面均带保护标注；allow_paths 白名单与
// TEMP 仍放行（白名单折放行留痕带 Rule）。
func TestWriteDenyExitAndText(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	// Bash 面：deny + 两个关键短语。
	v := Analyze("Bash", `echo x > /e/out/f.log`, "", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("项目外写入应 ask（2026-11-15 三策）：得 %v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	for _, sub := range []string{"需批准", "写入目标在项目外", "不要因此停止", "zb rule allow add", "建议"} {
		if !strings.Contains(v.Reason, sub) {
			t.Fatalf("deny 文案缺 %q：%q", sub, v.Reason)
		}
	}
	// Write 面：同 deny 同文案。
	v = Analyze("Write", "", "/e/out/x.txt", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionAsk || !strings.Contains(v.Reason, "不要因此停止") || !strings.Contains(v.Reason, "zb rule allow add") {
		t.Fatalf("Write 面应 ask+引导文案（2026-11-15 三策）：%+v", v)
	}
	// 白名单路径仍放行（全量豁免折放行留痕，带 Rule；目录条目须带尾分隔符）。
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`}}
	if v := Analyze("Bash", `touch E:\.zcode_tool\x`, "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("白名单写入应豁免留痕放行：%+v", v)
	}
	// TEMP 仍放行。
	if v := Analyze("Bash", `echo x > $TEMP/x.log`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionAllow {
		t.Fatalf("TEMP 写入应放行：%+v", v)
	}
	// R-del 保持 ask（删除保留人工批准面）。
	if v := Analyze("Bash", `rm -rf /e/data/x`, "", cwd, root, temps, protects, RulesFile{}); v.Decision != DecisionAsk || v.Rule != "R-del" {
		t.Fatalf("项目外删除应仍 ask：%+v", v)
	}
	// varHead 仍 deny 且走全路径展开文案（非白名单引导文案）。
	v = Analyze("Bash", `echo x > $MYDATA/out.log`, "", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionDeny || !strings.Contains(v.Reason, "全路径展开") || strings.Contains(v.Reason, "zb rule allow add") {
		t.Fatalf("首段变量应走 varHead deny 文案：%+v", v)
	}
	// protect 命中：Bash 与 Write 两面均 deny+保护标注。
	v = Analyze("Bash", `echo x > E:\.zcode_data\db\x.db`, "", cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionDeny || !strings.Contains(v.Reason, "保护名单") {
		t.Fatalf("Bash 写数据根应 deny+保护标注：%+v", v)
	}
	v = Analyze("Write", "", `E:\.zcode_data\db\y.db`, cwd, root, temps, protects, RulesFile{})
	if v.Decision != DecisionDeny || !strings.Contains(v.Reason, "保护名单") {
		t.Fatalf("Write 写数据根应 deny+保护标注：%+v", v)
	}
}

// TestHostSubWhitelistRevoked 宿主子会话白名单撤销（2026-11-16，宿主子会话
// 围栏待遇）：HostSubChecker 注入命中时 allow_paths 只对项目内目标继续豁免
// ——项目外白名单目标翻转回 R-write/R-del ask 流（cmd 层出口折 deny-hostsub）；
// 非宿主会话/项目内路径行为零变化。白名单目录用虚构路径（guard 判定纯文本
// 分析不触盘，同 allowpaths_test 口径），避开保护名单与 tempDirs。
func TestHostSubWhitelistRevoked(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`C:\Users\u\wl\`}}
	target := `C:\Users\u\wl\out.txt`

	prev := HostSubChecker
	defer func() { HostSubChecker = prev }()

	// 回归基线：Checker=nil（默认）白名单照旧放行（Write 面 + Bash 面 R-del）。
	if v := Analyze("Write", "", target, cwd, root, temps, protects, rf); v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("Checker=nil 白名单写应放行留痕：%+v", v)
	}
	if v := Analyze("Bash", "rm -rf /c/Users/u/wl/x.tmp", "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow || v.Rule != "R-del" {
		t.Fatalf("Checker=nil 白名单 rm 应放行留痕：%+v", v)
	}

	HostSubChecker = func(sid string) bool { return sid == "host-1" }

	// 宿主子会话：白名单项目外目标翻转 ask（Write/R-del 两面）。
	if v := AnalyzeSession("Write", "", target, "", cwd, root, "host-1", temps, protects, rf); v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("宿主子会话白名单项目外写应翻转 ask：%+v", v)
	}
	if v := AnalyzeSession("Bash", "rm -rf /c/Users/u/wl/x.tmp", "", "", cwd, root, "host-1", temps, protects, rf); v.Decision != DecisionAsk || v.Rule != "R-del" {
		t.Fatalf("宿主子会话白名单项目外删应翻转 ask：%+v", v)
	}
	// 非宿主会话：白名单照旧放行。
	if v := AnalyzeSession("Write", "", target, "", cwd, root, "main-2", temps, protects, rf); v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("非宿主会话白名单应照旧放行：%+v", v)
	}
	// 项目内目标：宿主子会话不受影响（撤销只动项目外面，项目内本就放行）。
	if v := AnalyzeSession("Write", "", `F:\proj\a.txt`, "", cwd, root, "host-1", temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("项目内写应不受宿主子会话影响（放行）：%+v", v)
	}
	// 项目外非白名单目标：宿主子会话照常 ask（判定与主会话同，出口分通道）。
	if v := AnalyzeSession("Write", "", `D:\elsewhere\x.txt`, "", cwd, root, "host-1", temps, protects, rf); v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("项目外非白名单写应 ask：%+v", v)
	}
}

// TestWriteFaceVarDotDot M1 ⑧：Write 工具面×变量+字面 .. 组合（既有 Write
// 测试只有 $TMP/x 常规态）。锚定前缀 allowed 才可达的漏判面：$TMP/ 锚定下
// 的字面 ..、..$Y 前缀粘连、$d..$e 中缀粘连一律判外 ask；正常变量态放行
// 回归（M1 ②④）。
func TestWriteFaceVarDotDot(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		filePath string
		want     Decision
	}{
		{"$TMP/x 常规放行回归", "$TMP/x.txt", DecisionAllow},
		{"$TMP/$d/../x.txt 锚定+字面 .. 判外", "$TMP/$d/../x.txt", DecisionAsk},
		{"$TMP/..$X 前缀粘连判外", "$TMP/..$X", DecisionAsk},
		{"$TMP/$d..$e 中缀粘连判外", "$TMP/$d..$e", DecisionAsk},
		{"$TMP/.$X./z 夹点判外", "$TMP/.$X./z", DecisionAsk},
		{"${X:-../..} 默认值判外", "$TMP/${X:-../..}", DecisionAsk},
		{"项目内锚定+中缀变量放行回归", `F:\proj\$d\out.txt`, DecisionAllow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := AnalyzeSession("Write", "", tc.filePath, "", cwd, root, "s-w1", temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("得 %v/%s/%q，want %v", v.Decision, v.Rule, v.Reason, tc.want)
			}
		})
	}
}
