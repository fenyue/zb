package guard

import (
	"encoding/base64"
	"testing"
	"unicode/utf16"
)

// encodePS 构造 -EncodedCommand 实参（base64(UTF-16LE)）。
func encodePS(s string) string {
	u := utf16.Encode([]rune(s))
	raw := make([]byte, len(u)*2)
	for i, v := range u {
		raw[2*i] = byte(v)
		raw[2*i+1] = byte(v >> 8)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// TestPowerShellWriteDeleteMatrix PowerShell 方言写删面（2026-11-23 三版：
// 矩阵 48 条漏放中的 ②③④⑧⑨⑩⑪ 与别名族全部收口；项目内/读型方法零误报）。
func TestPowerShellWriteDeleteMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		// —— 写动词与参数/位置参数 ——
		{"Set-Content -Path 项目外", `Set-Content -Path F:\outside\a.txt -Value x`, DecisionAsk, "R-write"},
		{"Set-Content -LiteralPath 项目外", `Set-Content -LiteralPath F:\outside\a.txt -Value x`, DecisionAsk, "R-write"},
		{"Set-Content 位置参数项目外", `Set-Content F:\outside\a.txt x`, DecisionAsk, "R-write"},
		{"Add-Content 项目外", `Add-Content -Path F:\outside\a.txt -Value x`, DecisionAsk, "R-write"},
		{"Out-File 项目外", `Get-Process | Out-File -FilePath F:\outside\p.txt`, DecisionAsk, "R-write"},
		{"New-Item 目录项目外", `New-Item -Path F:\outside\d -ItemType Directory`, DecisionAsk, "R-write"},
		{"Clear-Content 项目外", `Clear-Content -Path F:\outside\a.txt`, DecisionAsk, "R-write"},
		{"Compress-Archive 目标项目外", `Compress-Archive -Path .\a -DestinationPath F:\outside\a.zip`, DecisionAsk, "R-write"},
		{"Invoke-WebRequest -OutFile 项目外", `Invoke-WebRequest -Uri http://x/a -OutFile F:\outside\a.bin`, DecisionAsk, "R-write"},
		// —— 复制/移动/改名（源端删除 + 目标端写入） ——
		{"Copy-Item 目标项目外", `Copy-Item .\a.txt F:\outside\a.txt`, DecisionAsk, "R-write"},
		{"Copy-Item -Destination 项目外", `Copy-Item -Path .\a.txt -Destination F:\outside\`, DecisionAsk, "R-write"},
		{"Move-Item 源项目外", `Move-Item F:\outside\a.txt .\a.txt`, DecisionAsk, "R-del"},
		{"Move-Item 目标项目外", `Move-Item .\a.txt F:\outside\a.txt`, DecisionAsk, "R-write"},
		{"Rename-Item 项目外", `Rename-Item -Path F:\outside\a.txt -NewName b.txt`, DecisionAsk, "R-del"},
		// —— 删除面 ——
		{"Remove-Item -Path 项目外", `Remove-Item -Path F:\outside\a.txt`, DecisionAsk, "R-del"},
		{"Remove-Item -LiteralPath 项目外", `Remove-Item -LiteralPath F:\outside\a.txt`, DecisionAsk, "R-del"},
		{"Remove-Item 位置参数 -Recurse", `Remove-Item F:\outside\d -Recurse`, DecisionAsk, "R-del"},
		{"ri 别名项目外", `ri F:\outside\a.txt`, DecisionAsk, "R-del"},
		{"rm 别名项目外", `rm -r F:\outside\d`, DecisionAsk, "R-del"},
		{"del 别名项目外", `del F:\outside\a.txt`, DecisionAsk, "R-del"},
		{"sc 别名项目外", `sc F:\outside\a.txt x`, DecisionAsk, "R-write"},
		// —— 变量中转（字面量赋值追踪） ——
		{"变量中转 Set-Content 项目外", `$p = 'F:\outside\a.txt'; Set-Content $p -Value x`, DecisionAsk, "R-write"},
		{"变量中转 Remove-Item 项目外", `$p='F:\outside\a.txt'; Remove-Item $p`, DecisionAsk, "R-del"},
		// —— .NET 静态方法 ——
		{"[IO.File]::WriteAllText 项目外", `[IO.File]::WriteAllText('F:\outside\a.txt','x')`, DecisionAsk, "R-write"},
		{"[IO.File]::Delete 项目外", `[IO.File]::Delete('F:\outside\a.txt')`, DecisionAsk, "R-del"},
		{"[IO.Directory]::Delete 项目外", `[IO.Directory]::Delete('F:\outside\d',$true)`, DecisionAsk, "R-del"},
		{"[IO.File]::AppendAllText 项目外", `[IO.File]::AppendAllText('F:\outside\a.txt','x')`, DecisionAsk, "R-write"},
		// —— 包装器/powershell 入口 ——
		{"powershell -Command Set-Content 项目外", `powershell -Command "Set-Content -Path F:\outside\a.txt -Value x"`, DecisionAsk, "R-write"},
		{"pwsh -c Remove-Item 项目外", `pwsh -NoProfile -c "Remove-Item -Path F:\outside\a.txt"`, DecisionAsk, "R-del"},
		{"-Command 单引号 Remove-Item 项目外", `powershell -Command 'Remove-Item F:\outside\a.txt -Force'`, DecisionAsk, "R-del"},
		{"-EncodedCommand 解码后判删", `powershell -EncodedCommand ` + encodePS(`Remove-Item 'F:\outside\a.txt' -Force`), DecisionAsk, "R-del"},
		{"-File 外部脚本不透明", `powershell -File F:\outside\run.ps1`, DecisionDeny, "R-opaque-exec"},
		{"-File 项目内脚本放行", `powershell -File F:\proj\tmp\run.ps1`, DecisionAllow, ""},
		{"管道 gci 项目外 | Remove-Item", `gci F:\outside | Remove-Item -Force`, DecisionAsk, "R-del"},
		// —— PS 脚本上下文内的双义别名（rm/del/cp 在 -Command 串里是 PS 别名） ——
		{"PS 上下文 rm -r 项目外", `powershell -NoProfile -Command "rm -r F:\outside\dir"`, DecisionAsk, "R-del"},
		{"PS 上下文 del 项目外", `powershell -NoProfile -Command "del F:\outside\a.txt"`, DecisionAsk, "R-del"},
		{"PS 上下文 cp 目标项目外", `powershell -Command "cp .\a.txt F:\outside\a.txt"`, DecisionAsk, "R-write"},
		// —— 项目内/读型零误报 ——
		{"Set-Content 项目内放行", `Set-Content -Path .\out.txt -Value x`, DecisionAllow, ""},
		{"Copy-Item 项目内放行", `Copy-Item .\a.txt .\b.txt`, DecisionAllow, ""},
		{"Remove-Item 项目内放行", `Remove-Item -Recurse .\tmp\cache`, DecisionAllow, ""},
		{"[IO.File] 读型放行", `[IO.File]::ReadAllText('F:\outside\a.txt')`, DecisionAllow, ""},
		{"[IO.File]::Exists 放行", `[IO.File]::Exists('F:\outside\a.txt')`, DecisionAllow, ""},
		{"powershell 无写删动词放行", `powershell -NoProfile -Command Get-Process`, DecisionAllow, ""},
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
