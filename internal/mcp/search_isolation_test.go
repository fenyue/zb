// search_isolation_test.go：二轮评审整改的回归（task/2026-11-28-zb-MCP新增grep
// 与glob工具.md T8）——rg 子进程配置隔离、flag 注入、盘符两形态、glob 白名单
// 越界文案、超时分支与进程回收。
package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestGrepRGConfigIsolated：RIPGREP_CONFIG_PATH 指向含 `--pre=<会写标记文件的
// 脚本>` 的配置时，grep 与 glob 两条启动路径都不得执行它。变量名覆盖大小写
// 两种写法（Windows 环境变量名不分大小写）。
func TestGrepRGConfigIsolated(t *testing.T) {
	rg := realRG(t)
	for _, envName := range []string{"RIPGREP_CONFIG_PATH", "ripgrep_config_path"} {
		t.Run(envName, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "pre_marker.txt")
			var pre, body string
			if runtime.GOOS == "windows" {
				pre = filepath.Join(dir, "pre.cmd")
				body = "@echo off\r\necho PRE_RAN>\"" + marker + "\"\r\n"
			} else {
				pre = filepath.Join(dir, "pre.sh")
				body = "#!/bin/sh\necho PRE_RAN >'" + marker + "'\n"
			}
			if err := os.WriteFile(pre, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := filepath.Join(dir, "rgrc")
			if err := os.WriteFile(cfg, []byte("--pre="+pre+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(envName, cfg)

			data := filepath.Join(dir, "data")
			if err := os.MkdirAll(data, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, "a.txt"), []byte("needle line\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// 对照组：不经 runRG 直接起 rg，证明本夹具的 --pre 真能写标记
			//（否则「标记不存在」只是夹具失效的假绿）。pre 脚本不回显内容，
			// 故 rg 退 1 且无输出是对照组的正常形态——只以标记文件论。
			_, _ = exec.Command(rg, "-n", "-e", "needle", "--", data).CombinedOutput()
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("对照组：--pre 未执行（夹具失效，本用例无证明力）: %v", err)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}

			// runRG 直调。
			res := runRG(context.Background(), rg, []string{"-n", "-e", "needle", "--", data}, 10)
			if res.Err != "" || len(res.Lines) != 1 {
				t.Fatalf("runRG 应恰好 1 行: %+v", res)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("runRG：--pre 仍被执行（RIPGREP_CONFIG_PATH 未隔离），stat err=%v", err)
			}

			// 工具层两条启动路径。
			text, isErr := callSearch(t, "grep", `{"pattern":"needle","path":`+jsonStr(data)+`}`)
			if isErr || !strings.Contains(text, "a.txt:1:needle line") {
				t.Fatalf("grep 异常: (%q, %v)", text, isErr)
			}
			text, isErr = callSearch(t, "glob", `{"pattern":"*.txt","path":`+jsonStr(data)+`}`)
			if isErr || !strings.Contains(text, "a.txt") {
				t.Fatalf("glob 异常: (%q, %v)", text, isErr)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("工具层：--pre 仍被执行，stat err=%v", err)
			}
		})
	}
}

// TestGrepRGChildEnvStripsConfigVar：rgChildEnv 剥名字不分大小写的
// RIPGREP_CONFIG_PATH，其余变量原样保留。
func TestGrepRGChildEnvStripsConfigVar(t *testing.T) {
	t.Setenv("Ripgrep_Config_Path", "x")
	t.Setenv("ZB_T_KEEP_ME", "v=1")
	env := rgChildEnv()
	kept := false
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, rgConfigEnv) {
			t.Fatalf("rgChildEnv 仍含 %q", kv)
		}
		if k == "ZB_T_KEEP_ME" {
			kept = kv == "ZB_T_KEEP_ME=v=1"
		}
	}
	if !kept {
		t.Fatalf("rgChildEnv 丢了无关变量（值内含 = 须原样）: %d 项", len(env))
	}
}

// TestGrepFlagInjection：pattern/glob/path 以 - 开头恒为数据，不被 rg 当开关。
func TestGrepFlagInjection(t *testing.T) {
	realRG(t)
	dir := t.TempDir()
	// 目录名以 - 开头：若被当开关，rg 报「无法识别的参数」退 2。
	dashDir := filepath.Join(dir, "-dashdir")
	if err := os.MkdirAll(dashDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 文件名本身以 - 开头，供 glob 值以 - 开头的用例使用。
	dashFile := filepath.Join(dashDir, "-dash.txt")
	if err := os.WriteFile(dashFile, []byte("-n -i --pre=x needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, pat := range []string{"-n", "-i", "--pre=x"} {
		text, isErr := callSearch(t, "grep", `{"pattern":`+jsonStr(pat)+`,"path":`+jsonStr(dashDir)+`}`)
		if isErr || !strings.Contains(text, "-dash.txt:1:") {
			t.Errorf("pattern %q 应作为字面量命中，实得 (%q, %v)", pat, text, isErr)
		}
	}
	// glob 参数以 - 开头：作为 -g 的值，不是开关。
	text, isErr := callSearch(t, "grep", `{"pattern":"needle","path":`+jsonStr(dir)+`,"glob":"-dash.txt"}`)
	if isErr || !strings.Contains(text, "-dash.txt:1:") {
		t.Errorf("glob=-dash.txt 应作为过滤值命中文件，实得 (%q, %v)", text, isErr)
	}
	// glob 工具的 pattern 以 - 开头：同为 -g 的值。
	text, isErr = callSearch(t, "glob", `{"pattern":"-dash.txt","path":`+jsonStr(dir)+`}`)
	if isErr || !strings.Contains(text, "-dash.txt") {
		t.Errorf("glob pattern=-dash.txt 应匹配文件名，实得 (%q, %v)", text, isErr)
	}
	// path 本身以 - 开头（相对服务 cwd）：-- 之后恒为位置参数。
	t.Chdir(dir)
	text, isErr = callSearch(t, "glob", `{"pattern":"*.txt","path":"-dashdir"}`)
	if isErr || !strings.Contains(text, "-dash.txt") {
		t.Errorf("path=-dashdir 异常: (%q, %v)", text, isErr)
	}
}

// TestGrepDriveLetterForms：path 的正斜杠/反斜杠两种盘符形态等价。
func TestGrepDriveLetterForms(t *testing.T) {
	realRG(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "d.txt"), []byte("driveform needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vol := filepath.VolumeName(dir) // "" 于非 Windows
	if vol == "" {
		t.Skip("非盘符路径环境，无两种形态可对照（未执行≠通过）")
	}
	fwd := strings.ReplaceAll(dir, "\\", "/")
	if fwd == dir {
		t.Skip("cwd 形态已是正斜杠，无两种形态可对照")
	}
	for _, c := range []struct{ name, args string }{
		{"grep 反斜杠", `{"pattern":"driveform","path":` + jsonStr(dir) + `}`},
		{"grep 正斜杠", `{"pattern":"driveform","path":` + jsonStr(fwd) + `}`},
		{"glob 反斜杠", `{"pattern":"*.txt","path":` + jsonStr(dir) + `}`},
		{"glob 正斜杠", `{"pattern":"*.txt","path":` + jsonStr(fwd) + `}`},
	} {
		text, isErr := callSearch(t, "grep", c.args)
		if strings.HasPrefix(c.name, "glob") {
			text, isErr = callSearch(t, "glob", c.args)
		}
		if isErr || !strings.Contains(text, "d.txt") {
			t.Errorf("%s 异常: (%q, %v)", c.name, text, isErr)
		}
	}
}

// TestGlobWhitelistSemantics：`*` 形态会列出被 .gitignore 忽略与隐藏的文件
// ——文案必须如实陈述（禁写「遵守 .gitignore」），行为与之相符。
func TestGlobWhitelistSemantics(t *testing.T) {
	realRG(t)
	// 文案断言（tools/list 实际下发内容）。
	sv := New(nil, "t")
	lines := runFeedWith(t, sv, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	listed := lines[0]
	if strings.Contains(listed, "遵守 .gitignore") {
		t.Fatalf("glob 文案不得出现「遵守 .gitignore」: %s", listed)
	}
	if !strings.Contains(descGlob, "会列出被 .gitignore 忽略与隐藏的文件") ||
		!strings.Contains(descGrep, "缺省为服务进程 cwd") || !strings.Contains(descGlob, "缺省为服务进程 cwd") {
		t.Fatalf("描述缺白名单/缺省 cwd 警示: %q / %q", descGlob, descGrep)
	}

	// 行为断言：临时 git 仓库内，忽略文件与隐藏文件都被 * 列出。
	dir := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("无 git，无法构造 .gitignore 生效的仓库（未执行≠通过）")
	}
	for name, body := range map[string]string{".gitignore": "ignored.txt\n", "ignored.txt": "x\n", ".hidden.txt": "x\n", "keep.txt": "x\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range [][]string{{"init", "-q"}, {"check-ignore", "ignored.txt"}} {
		cmd := exec.Command(git, a...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if a[0] == "init" && err != nil {
			t.Fatal(err)
		}
		// 对照组：.gitignore 确实生效（否则列出不算越界）。
		if a[0] == "check-ignore" && err != nil {
			t.Fatalf("对照组：ignored.txt 未被 git 忽略，夹具失效: %v %s", err, out)
		}
	}
	for _, pat := range []string{"*", "**/*"} {
		text, isErr := callSearch(t, "glob", `{"pattern":`+jsonStr(pat)+`,"path":`+jsonStr(dir)+`}`)
		if isErr {
			t.Fatalf("glob %q 报错: %q", pat, text)
		}
		for _, f := range []string{"keep.txt", "ignored.txt", ".hidden.txt"} {
			if !strings.Contains(text, f) {
				t.Errorf("glob %q 应列出 %s（白名单越界是现行语义）: %q", pat, f, text)
			}
		}
	}
	// grep 的 glob 参数同义：被忽略的文件也会进搜索。
	text, isErr := callSearch(t, "grep", `{"pattern":"x","path":`+jsonStr(dir)+`,"glob":"*.txt","mode":"files"}`)
	if isErr || !strings.Contains(text, "ignored.txt") {
		t.Errorf("grep glob 白名单应纳入被忽略文件: (%q, %v)", text, isErr)
	}
}

// TestGrepRGTimeout：超时分支报错、不悬挂，且子进程被回收。
func TestGrepRGTimeout(t *testing.T) {
	dir := t.TempDir()
	var rg, body string
	if runtime.GOOS == "windows" {
		rg = filepath.Join(dir, "slowrg.cmd")
		// 自循环心跳：进程被回收后心跳停止增长。
		body = "@echo off\r\n:loop\r\necho x>>\"" + filepath.Join(dir, "beat") + "\"\r\nping -n 2 127.0.0.1 >nul\r\ngoto loop\r\n"
	} else {
		rg = filepath.Join(dir, "slowrg.sh")
		body = "#!/bin/sh\nwhile true; do echo x >>'" + filepath.Join(dir, "beat") + "'; sleep 1; done\n"
	}
	if err := os.WriteFile(rg, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZB_RG", rg)
	old := rgTimeout
	rgTimeout = 1500 * time.Millisecond
	defer func() { rgTimeout = old }()

	start := time.Now()
	res := runRG(context.Background(), rg, []string{"--files", "--", dir}, 10)
	elapsed := time.Since(start)
	if !strings.Contains(res.Err, "rg 超时") {
		t.Fatalf("应报超时，实得 %+v（耗时 %s）", res, elapsed)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("超时分支耗时过长 %s（上限 10s）", elapsed)
	}
	beat := filepath.Join(dir, "beat")
	count := func() int {
		b, err := os.ReadFile(beat)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "x")
	}
	if count() == 0 {
		t.Fatal("夹具失效：慢 rg 从未运行")
	}
	time.Sleep(3 * time.Second)
	n1 := count()
	time.Sleep(3 * time.Second)
	n2 := count()
	if n2 != n1 {
		t.Fatalf("超时后子进程仍在运行（心跳 %d→%d），未回收", n1, n2)
	}
}
