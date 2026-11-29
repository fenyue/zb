package guard

import "testing"

// TestBashExtraVerbsMatrix 2026-11-23 三版补面：rsync/tar/curl/wget/mkdir/ln/
// dd/truncate 写目标与 mv 源端删除面（矩阵存量漏放收口），项目内零误报。
func TestBashExtraVerbsMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		{"mv 源在外=删外部", `mv /f/outside/a.txt ./a.txt`, DecisionAsk, "R-del"},
		{"mv 目标在外=写外部", `mv ./a.txt /f/outside/a.txt`, DecisionAsk, "R-write"},
		{"mv 双端项目内放行", `mv ./a.txt ./tmp/a.txt`, DecisionAllow, ""},
		{"rsync --delete 目的在外", `rsync -a --delete src/ /f/outside/dst/`, DecisionAsk, "R-del"},
		{"rsync 目的在外（无 delete）", `rsync -a src/ /f/outside/dst/`, DecisionAsk, "R-write"},
		{"rsync 项目内放行", `rsync -a src/ ./tmp/dst/`, DecisionAllow, ""},
		{"tar 解包 -C 在外", `tar -xf x.tar -C /f/outside`, DecisionAsk, "R-write"},
		{"tar 建包归档在外", `tar -czf /f/outside/a.tgz .`, DecisionAsk, "R-write"},
		{"tar 解包到项目内放行", `tar -xf x.tar -C ./tmp`, DecisionAllow, ""},
		{"tar 建包归档项目内放行", `tar -czf ./tmp/a.tgz .`, DecisionAllow, ""},
		{"curl -o 在外", `curl -s http://x/a -o /f/outside/a.bin`, DecisionAsk, "R-write"},
		{"curl --output= 在外", `curl -s http://x/a --output=/f/outside/a.bin`, DecisionAsk, "R-write"},
		{"curl -o 项目内放行", `curl -s http://x/a -o ./tmp/a.bin`, DecisionAllow, ""},
		{"wget -O 在外", `wget http://x/a -O /f/outside/a.bin`, DecisionAsk, "R-write"},
		{"mkdir 在外", `mkdir -p /f/outside/d`, DecisionAsk, "R-write"},
		{"mkdir 项目内放行", `mkdir -p ./tmp/d`, DecisionAllow, ""},
		{"ln 链接名在外", `ln -s ./a.txt /f/outside/l`, DecisionAsk, "R-write"},
		{"dd of= 在外", `dd if=/dev/zero of=/f/outside/a bs=1 count=1`, DecisionAsk, "R-write"},
		{"truncate 在外", `truncate -s 0 /f/outside/a`, DecisionAsk, "R-write"},
		{"cp 源在外目标在内放行", `cp /f/outside/a.txt ./a.txt`, DecisionAllow, ""},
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
