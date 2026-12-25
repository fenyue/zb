package main

// REQ-019 敏感面破坏性测试第二轮（2026-12-25）：scripts/test.sh 与
// scripts/regress.sh 的 --trigger 探测。用临时假 zb（PATH 置顶）验证：
// 旧 zb（帮助无 --trigger、收到 --trigger exit 2）下回归门仍可成功且不传
// --trigger；新 zb 下带 --trigger test / --trigger regress；两脚本 bash -n
// 通过且无 bash 3.2 不支持语法。

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func d2RepoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) 失败")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func d2RequireBash(t *testing.T) string {
	t.Helper()
	p := traceBashPath()
	var path string
	if filepath.IsAbs(p) {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			path = p
		}
	}
	if path == "" {
		if lp, err := exec.LookPath(p); err == nil {
			path = lp
		}
	}
	if path == "" {
		t.Skipf("bash 不可用（%q），跳过脚本探测用例", p)
	}
	// 自校：当前环境能否真正启动 Git Bash（受限沙箱可能 0xC0000142 NtCreateDirectoryObject）
	out, err := exec.Command(path, "-c", "echo ok").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Skipf("当前环境无法启动 Git Bash（%q 探针失败: err=%v out=%q；受限沙箱已知 0xC0000142）；脚本探测/语法用例需在可运行 bash 的环境（Mac 或正常 Windows 会话）执行", path, err, out)
	}
	return path
}

// d2WriteFakeZb 在 dir 写一个假 zb 脚本：
//   - supportsTrigger=false：帮助文本不含 --trigger；收到 --trigger 参数 exit 2；
//   - supportsTrigger=true：帮助文本含 --trigger；接受 --trigger；
//   - 两种情况下 `zb trace run ...` 都把完整参数行追加到 $FAKE_ZB_LOG 并 exit 0。
func d2WriteFakeZb(t *testing.T, dir string, supportsTrigger bool) {
	t.Helper()
	flag := "0"
	if supportsTrigger {
		flag = "1"
	}
	script := `#!/usr/bin/env bash
SUPPORTS=` + flag + `
if [ "$1" = "trace" ] && [ "$2" = "run" ] && [ "$3" = "-h" ]; then
  if [ "$SUPPORTS" = "1" ]; then
    echo "usage: zb trace run [--dir D] [--trigger cli|verify|test|deploy|regress|commit]"
  else
    echo "usage: zb trace run [--dir D] [--if-exists] [--timeout 120s]"
  fi
  exit 0
fi
for a in "$@"; do
  if [ "$a" = "--trigger" ]; then
    if [ "$SUPPORTS" != "1" ]; then
      echo "flag provided but not defined: -trigger" >&2
      exit 2
    fi
  fi
done
if [ "$1" = "trace" ] && [ "$2" = "run" ]; then
  printf '%s\n' "$*" >> "$FAKE_ZB_LOG"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "zb"), []byte(script), 0o755); err != nil {
		t.Fatalf("写假 zb: %v", err)
	}
}

// d2ScriptEnv 构造子进程环境：过滤 ZB_BIN/FAKE_ZB_LOG/PATH 后置顶假 zb 目录。
func d2ScriptEnv(t *testing.T, fakeDir, logPath string) []string {
	t.Helper()
	origPath := os.Getenv("PATH")
	env := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		if i := strings.IndexByte(e, '='); i >= 0 {
			switch {
			case strings.EqualFold(e[:i], "ZB_BIN"),
				strings.EqualFold(e[:i], "FAKE_ZB_LOG"),
				strings.EqualFold(e[:i], "PATH"):
				continue
			}
		}
		env = append(env, e)
	}
	env = append(env,
		"PATH="+fakeDir+string(os.PathListSeparator)+origPath,
		"FAKE_ZB_LOG="+logPath,
	)
	return env
}

func d2BashCmd(t *testing.T, dir string, env []string, args ...string) (int, string) {
	t.Helper()
	bash := d2RequireBash(t)
	cmd := exec.Command(bash, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), string(out)
	}
	t.Fatalf("bash %v 启动失败: %v\n%s", args, err, out)
	return -1, ""
}

func d2ReadLogLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("读假 zb 日志: %v", err)
	}
	var out []string
	for _, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			out = append(out, ln)
		}
	}
	return out
}

// d2ExtractFunc 从脚本抽取 `name() {` 到列 0 的 `}` 的完整函数定义（test.sh
// 门片段回归用，避免运行整份测试脚本）。
func d2ExtractFunc(t *testing.T, scriptPath, name string) string {
	t.Helper()
	data, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("读 %s: %v", scriptPath, err)
	}
	lines := strings.Split(string(data), "\n")
	start := -1
	for i, ln := range lines {
		if strings.HasPrefix(ln, name+"() {") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("%s 未找到函数 %s()", scriptPath, name)
	}
	end := -1
	for i := start + 1; i < len(lines); i++ {
		if lines[i] == "}" {
			end = i
			break
		}
	}
	if end < 0 {
		t.Fatalf("%s 函数 %s 未闭合", scriptPath, name)
	}
	return strings.Join(lines[start:end+1], "\n")
}

// TestDestructive2ScriptsProbeOldZb 旧 zb（不认 --trigger）：夹具自校后验证
// regress.sh 与 test.sh run_trace_gate 片段均成功且不传 --trigger。
func TestDestructive2ScriptsProbeOldZb(t *testing.T) {
	d2RequireBash(t)
	root := d2RepoRoot(t)
	fakeDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "old-zb.log")
	d2WriteFakeZb(t, fakeDir, false)
	env := d2ScriptEnv(t, fakeDir, logPath)

	// 夹具自校：帮助无 --trigger；收到 --trigger exit 2
	rc, help := d2BashCmd(t, root, env, "-c", "zb trace run -h")
	if rc != 0 || strings.Contains(help, "--trigger") {
		t.Fatalf("旧假 zb 自校失败: rc=%d help=%q（帮助应不含 --trigger）", rc, help)
	}
	rc, out := d2BashCmd(t, root, env, "-c", "zb trace run --trigger test")
	if rc != 2 {
		t.Fatalf("旧假 zb 收到 --trigger 应 exit 2，实得 %d out=%q（夹具失效）", rc, out)
	}
	if lines := d2ReadLogLines(t, logPath); len(lines) != 0 {
		t.Fatalf("旧假 zb 拒绝 --trigger 时不应写调用日志: %v", lines)
	}

	// regress.sh：旧 zb 下成功且不传 --trigger
	rc, out = d2BashCmd(t, root, env, "scripts/regress.sh")
	if rc != 0 {
		t.Fatalf("[FINDING-P1] 旧 zb 下 regress.sh 失败 rc=%d\n%s", rc, out)
	}
	if !strings.Contains(out, "不支持 --trigger") {
		t.Errorf("regress.sh 旧 zb 应提示不支持 --trigger: %s", out)
	}
	lines := d2ReadLogLines(t, logPath)
	if len(lines) != 1 {
		t.Fatalf("regress.sh 应调用 zb trace run 恰 1 次，实得 %d: %v", len(lines), lines)
	}
	if strings.Contains(lines[0], "--trigger") {
		t.Errorf("[FINDING-P1] 旧 zb 下 regress.sh 仍传 --trigger: %q", lines[0])
	}
	if !strings.Contains(lines[0], "trace run --dir ") {
		t.Errorf("regress.sh 调用参数异常: %q", lines[0])
	}
	_ = os.Remove(logPath)

	// test.sh 的 run_trace_gate 片段（抽出函数体运行，等价回归门命令）
	body := d2ExtractFunc(t, filepath.Join(root, "scripts", "test.sh"), "run_trace_gate")
	frag := "set -euo pipefail\n" + body + "\nrun_trace_gate\n"
	rc, out = d2BashCmd(t, root, env, "-c", frag)
	if rc != 0 {
		t.Fatalf("[FINDING-P1] 旧 zb 下 test.sh 回归门片段失败 rc=%d\n%s", rc, out)
	}
	if !strings.Contains(out, "不支持 --trigger") {
		t.Errorf("test.sh 回归门旧 zb 应提示不支持 --trigger: %s", out)
	}
	lines = d2ReadLogLines(t, logPath)
	if len(lines) != 1 {
		t.Fatalf("test.sh 回归门应调用 zb trace run 恰 1 次，实得 %d: %v", len(lines), lines)
	}
	if strings.Contains(lines[0], "--trigger") {
		t.Errorf("[FINDING-P1] 旧 zb 下 test.sh 回归门仍传 --trigger: %q", lines[0])
	}
	if !strings.Contains(lines[0], "--if-exists") || !strings.Contains(lines[0], "--timeout 180s") {
		t.Errorf("test.sh 回归门参数缺 --if-exists/--timeout 180s: %q", lines[0])
	}
}

// TestDestructive2ScriptsProbeNewZb 新 zb（认 --trigger）：regress.sh 带
// --trigger regress；test.sh 门片段带 --trigger test。
func TestDestructive2ScriptsProbeNewZb(t *testing.T) {
	d2RequireBash(t)
	root := d2RepoRoot(t)
	fakeDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "new-zb.log")
	d2WriteFakeZb(t, fakeDir, true)
	env := d2ScriptEnv(t, fakeDir, logPath)

	// 夹具自校：帮助含 --trigger；--trigger 被接受并记录日志
	rc, help := d2BashCmd(t, root, env, "-c", "zb trace run -h")
	if rc != 0 || !strings.Contains(help, "--trigger") {
		t.Fatalf("新假 zb 自校失败: rc=%d help=%q（帮助应含 --trigger）", rc, help)
	}
	rc, out := d2BashCmd(t, root, env, "-c", "zb trace run --trigger test")
	if rc != 0 {
		t.Fatalf("新假 zb 应接受 --trigger（exit 0），实得 %d out=%q", rc, out)
	}
	if lines := d2ReadLogLines(t, logPath); len(lines) != 1 || !strings.Contains(lines[0], "--trigger test") {
		t.Fatalf("新假 zb 日志自校失败: %v", lines)
	}
	_ = os.Remove(logPath)

	// regress.sh：带 --trigger regress，无旧版提示
	rc, out = d2BashCmd(t, root, env, "scripts/regress.sh")
	if rc != 0 {
		t.Fatalf("[FINDING-P1] 新 zb 下 regress.sh 失败 rc=%d\n%s", rc, out)
	}
	if strings.Contains(out, "不支持 --trigger") {
		t.Errorf("新 zb 下 regress.sh 不应打印旧版提示: %s", out)
	}
	lines := d2ReadLogLines(t, logPath)
	if len(lines) != 1 || !strings.Contains(lines[0], "--trigger regress") {
		t.Errorf("[FINDING-P1] 新 zb 下 regress.sh 应传 --trigger regress，实际日志: %v", lines)
	}
	_ = os.Remove(logPath)

	// test.sh 的 run_trace_gate 片段：带 --trigger test
	body := d2ExtractFunc(t, filepath.Join(root, "scripts", "test.sh"), "run_trace_gate")
	frag := "set -euo pipefail\n" + body + "\nrun_trace_gate\n"
	rc, out = d2BashCmd(t, root, env, "-c", frag)
	if rc != 0 {
		t.Fatalf("[FINDING-P1] 新 zb 下 test.sh 回归门片段失败 rc=%d\n%s", rc, out)
	}
	if strings.Contains(out, "不支持 --trigger") {
		t.Errorf("新 zb 下 test.sh 回归门不应打印旧版提示: %s", out)
	}
	lines = d2ReadLogLines(t, logPath)
	if len(lines) != 1 || !strings.Contains(lines[0], "--trigger test") {
		t.Errorf("[FINDING-P1] 新 zb 下 test.sh 回归门应传 --trigger test，实际日志: %v", lines)
	}
	if len(lines) == 1 && (!strings.Contains(lines[0], "--if-exists") || !strings.Contains(lines[0], "--timeout 180s")) {
		t.Errorf("test.sh 回归门参数缺 --if-exists/--timeout 180s: %q", lines[0])
	}
}

// TestDestructive2ScriptsSyntaxBash32 两脚本 bash -n 通过，且不含 bash 4+
// 语法（Mac 默认 bash 3.2 不支持）。
func TestDestructive2ScriptsSyntaxBash32(t *testing.T) {
	d2RequireBash(t)
	root := d2RepoRoot(t)
	banned := []string{"mapfile", "readarray", "declare -A", "typeset -A", "local -A", "|&", "&>>", "coproc", "wait -n", ";;&", ";&", ",,}", "^^}"}
	for _, rel := range []string{"scripts/test.sh", "scripts/regress.sh"} {
		p := filepath.Join(root, rel)
		rc, out := d2BashCmd(t, root, nil, "-n", rel)
		if rc != 0 {
			t.Errorf("[FINDING-P1] bash -n %s 失败 rc=%d\n%s", rel, rc, out)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s: %v", rel, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			trim := strings.TrimSpace(line)
			if strings.HasPrefix(trim, "#") {
				continue
			}
			for _, b := range banned {
				if strings.Contains(line, b) {
					t.Errorf("[FINDING-P2] %s:%d 含 bash 3.2 不支持的语法 %q: %s", rel, i+1, b, trim)
				}
			}
		}
	}
}
