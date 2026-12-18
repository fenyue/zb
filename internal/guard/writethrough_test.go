package guard

// writethrough_test.go：批次 D 写穿面（2026-11-26）——`\\?\` 长路径前缀、
// UNC 形态、junction 写穿（壳层预解析+前缀替换重判）、内联载荷 MSYS POSIX
// 路径提取。junction 用例走真实 mklink /J（非 Windows/建联失败环境 skip）；
// 其余用例纯函数零 IO（包内不变量）。

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// mklinkJ 测试内建目录联接（junction 无需特权；失败环境 skip 并注明）。
func mklinkJ(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junction 为 Windows 特性，非 Windows 环境跳过")
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J 建联接失败（环境不支持），跳过：%v：%s", err, string(out))
	}
}

// TestBatchDLongPrefixAndUNC `\\?\` 剥前缀与 UNC 判定：项目外形态同普通
// 盘符项目外（Ask R-write，11-15 三策 ask 面不变）、项目内长路径形态放行
// 方向不变、UNC 按明确项目外处理。
func TestBatchDLongPrefixAndUNC(t *testing.T) {
	cwd, root := `F:\proj`, `F:\proj`
	nrm := newNormalizer(cwd, nil)
	if got := nrm.normalize(`\\?\C:\Users\me\outside.txt`); got != "c:/users/me/outside.txt" {
		t.Fatalf(`normalize(\\?\C:\...)= %q want c:/users/me/outside.txt`, got)
	}
	if got := nrm.normalize(`\\?\UNC\server\share\x`); got != "/server/share/x" {
		t.Fatalf(`normalize(\\?\UNC\...)= %q want /server/share/x`, got)
	}
	if got := nrm.normalize(`\\server\share\x`); got != "/server/share/x" {
		t.Fatalf(`normalize(\\server\share\x)= %q want /server/share/x`, got)
	}
	if got := nrm.normalize(`F:\proj\inside.txt`); got != "f:/proj/inside.txt" {
		t.Fatalf("盘符形态对照被扰动: %q", got)
	}
	if got := nrm.normalize(`rel/sub/x`); got != "f:/proj/rel/sub/x" {
		t.Fatalf("相对路径语义被扰动: %q", got)
	}

	vLong := AnalyzeSession("Write", "", `\\?\C:\Users\me\outside.txt`, "x", cwd, root, "", nil, nil, RulesFile{})
	vCtrl := AnalyzeSession("Write", "", `C:\Users\me\outside.txt`, "x", cwd, root, "", nil, nil, RulesFile{})
	if vLong.Decision == DecisionAllow {
		t.Fatalf(`\\?\ 项目外写被放行（剥离失效）: %+v`, vLong)
	}
	if vLong.Decision != vCtrl.Decision || vLong.Rule != "R-write" {
		t.Fatalf(`\\?\ 形态与普通盘符形态判定不一致: long=%+v ctrl=%+v`, vLong, vCtrl)
	}
	vUnc := AnalyzeSession("Write", "", `\\?\UNC\server\share\x`, "x", cwd, root, "", nil, nil, RulesFile{})
	if vUnc.Decision != DecisionAsk || vUnc.Rule != "R-write" {
		t.Fatalf(`\\?\UNC 写应项目外 R-write ask: %+v`, vUnc)
	}
	vIn := AnalyzeSession("Write", "", `\\?\F:\proj\inside.txt`, "x", cwd, root, "", nil, nil, RulesFile{})
	if vIn.Decision != DecisionAllow {
		t.Fatalf("项目内长路径形态放行方向被改变: %+v", vIn)
	}
}

// TestBatchDInlineMSYSPOSIX 内联载荷 MSYS POSIX 路径提取（批次 C 遗留漏放
// 修复）：`/x/...` 单字母盘符挂载与 `/` 开头 POSIX 绝对路径在写目标语境
// 项目外（M1 ⑨后 windows 下 POSIX 普通绝对形态只认 MSYS 盘符挂载，darwin
// 维持原逻辑）；项目内 MSYS 形态与相对路径（含相对多段）行为与改动前一致。
func TestBatchDInlineMSYSPOSIX(t *testing.T) {
	cwd, root := `F:\proj`, `F:\proj`
	cases := []struct {
		name string
		cmd  string
		want Decision
		rule string
	}{
		{"MSYS 盘符挂载写项目外", `python -c "open('/e/outside/z.log','w').write('x')"`, DecisionDeny, "R-inline-write"},
		{"POSIX 普通绝对写项目外", `python -c "open('/usr/local/outside/x.txt','w').write('x')"`, DecisionDeny, "R-inline-write"},
		{"MSYS 项目内放行", `python -c "open('/f/proj/tmp/x.log','w').write('x')"`, DecisionAllow, ""},
		{"项目内相对写放行（改动前行为保持）", `python -c "open('x.log','w').write('x')"`, DecisionAllow, ""},
		{"相对多段路径不误提", `python -c "open('sub/dir/x.log','w').write('x')"`, DecisionAllow, ""},
		{"日期串不误提", `python -c "d='2026/11/26'; open('a.txt','w').write('x')"`, DecisionAllow, ""},
		{"正则字面量尾斜杠不误提（此前误 deny，尾斜杠=非文件路径）", `python -c "m=re.sub('/a/b/', '', s); open('x.log','w').write('x')"`, DecisionAllow, ""},
		{"对照：MSYS 项目外无尾斜杠仍拦（尾斜杠跳过不弱化保护面）", `python -c "open('/e/outside/z.log','w').write('x')"`, DecisionDeny, "R-inline-write"},
		// M1 ⑨（2026-12-18，12-06 审计误报清零）：URL 字面量提取前剥除——
		// URL-only 载荷不再凭「盘符支误吃 scheme 尾 p://h/f」判外；URL+真实
		// 盘符路径仍拦（盘符老形态不受新过滤器影响）。POSIX 普通绝对形态在
		// windows 改认 MSYS 盘符挂载（裸词/斜杠片段误报类），darwin 维持
		// 原逻辑 deny，见循环内平台分支。
		{"URL-only+写标记不判外（⑨ URL 剥除）", `python -c "fetch('http://h/f'); open('a.txt','w').write('x')"`, DecisionAllow, ""},
		{"URL+真实盘符路径仍拦（盘符老形态不受新过滤器影响）", `python -c "fetch('http://h/f'); open('C:/out/x.txt','w').write('x')"`, DecisionDeny, "R-inline-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, rule := tc.want, tc.rule
			if runtime.GOOS == "windows" && strings.HasPrefix(tc.name, "POSIX 普通绝对") {
				want, rule = DecisionAllow, "" // M1 ⑨：windows POSIX 支只认 MSYS 盘符挂载形态
			}
			v := Analyze("Bash", tc.cmd, "", cwd, root, nil, nil, RulesFile{})
			if v.Decision != want || (rule != "" && v.Rule != rule) {
				t.Fatalf("%q: decision=%v rule=%q want %v/%q（reason=%q）",
					tc.cmd, v.Decision, v.Rule, want, rule, v.Reason)
			}
		})
	}
}

// TestBatchDJunctionMapSubstitution 前缀替换重判纯函数单元：自身/后代/
// 最长前缀优先/未命中字面返回/inRoots 不含 tempDirs。
func TestBatchDJunctionMapSubstitution(t *testing.T) {
	a := &analysis{roots: []string{"f:/proj"}, junc: map[string]string{
		"f:/proj/jout":      "e:/out",
		"f:/proj/jout/deep": "f:/proj/real",
	}}
	if got, hit := a.reJunction("f:/proj/jout"); !hit || got != "e:/out" {
		t.Fatalf("自身替换: got=%q hit=%v", got, hit)
	}
	if got, _ := a.reJunction("f:/proj/jout/x/y"); got != "e:/out/x/y" {
		t.Fatalf("后代替换: %q", got)
	}
	if got, _ := a.reJunction("f:/proj/jout/deep/z"); got != "f:/proj/real/z" {
		t.Fatalf("最长前缀优先: %q", got)
	}
	if got, hit := a.reJunction("f:/proj/other"); hit || got != "f:/proj/other" {
		t.Fatalf("未命中应字面返回: got=%q hit=%v", got, hit)
	}
	if a.inRoots("c:/users/me/appdata/local/temp/x") {
		t.Fatalf("inRoots 不得含 tempDirs（junction 逃到临时区仍是写穿面）")
	}
	if !a.inRoots("f:/proj/sub/x") {
		t.Fatalf("inRoots 项目根内应命中")
	}
}

// TestBatchDJunctionBudgetAndCap 预算与候选上限（壳层解析有界红线）。
func TestBatchDJunctionBudgetAndCap(t *testing.T) {
	dir := t.TempDir()
	// 预算充足时存在目录可解析（Lstat+final-path 各 1）；预算=1 时不存在
	// 的路径耗尽预算 → fail-open false。
	bFull := MaxJunctionResolveStats
	if _, _, ok := ResolveNearestExistingAncestor(filepath.ToSlash(dir), &bFull); !ok {
		t.Fatalf("预算充足时应可解析")
	}
	b := 1
	if _, _, ok := ResolveNearestExistingAncestor(filepath.ToSlash(dir)+"/nope/deeper", &b); ok || b != 0 {
		t.Fatalf("预算耗尽应 false 且不穿底: ok=%v b=%d", ok, b)
	}
	// 候选上限：6 个根内候选只 resolve 前 4 个（超限字面判定）；另加根别名
	// 解析 1 次（cwd==root 跳过），总调用=5。
	calls := 0
	texts := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		texts = append(texts, `F:\proj\cand`+string(rune('a'+i))+`\x.txt`)
	}
	junc, _ := ResolveWriteThroughJunctions(texts, `F:\proj`, `F:\proj`,
		func(string) (string, string, bool) { calls++; return "", "", false })
	if calls != maxJunctionCandidates+1 {
		t.Fatalf("候选解析次数=%d want %d（含根别名 1 次）", calls, maxJunctionCandidates+1)
	}
	if len(junc) != 0 {
		t.Fatalf("解析全失败应零映射（fail-open）: %v", junc)
	}
}

// TestBatchDJunctionWriteThrough 真实 junction 端到端（analyzer+壳层预解析
// 组合面）：写穿 deny、junction 指向项目内放行、零值 rf 字面判定对照
// （fail-open 现状）、正常新建文件行为不变。
func TestBatchDJunctionWriteThrough(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	outside := filepath.Join(base, "outside")
	realIn := filepath.Join(proj, "real")
	for _, d := range []string{proj, outside, realIn} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("建夹具目录: %v", err)
		}
	}
	jOut := filepath.Join(proj, "jout")
	jIn := filepath.Join(proj, "jin")
	// 夹具前提：根路径解析结果与字面一致（根自身及链上无联接/8.3 短名）。
	// GitHub Actions windows runner 的 %TEMP% 链可能含 reparse point 或短名，
	// 使根被判为联接（ExtraRoots 非空）——该环境不适用本断言，skip 而非误报。
	probeBudget := MaxJunctionResolveStats
	if _, realProj, ok := ResolveNearestExistingAncestor(proj, &probeBudget); !ok || !strings.EqualFold(normBase(realProj), normBase(proj)) {
		t.Skipf("根路径解析与字面不一致（%s -> %s），夹具前提（根非联接）不成立", proj, realProj)
	}
	mklinkJ(t, jOut, outside)
	mklinkJ(t, jIn, realIn)

	budget := MaxJunctionResolveStats
	junc, extra := ResolveWriteThroughJunctions(
		[]string{jOut + `\x.txt`, jIn + `\y.txt`}, proj, proj,
		func(abs string) (string, string, bool) { return ResolveNearestExistingAncestor(abs, &budget) })
	if budget < 0 {
		t.Fatalf("stat 预算穿底: %d", budget)
	}
	if extra != nil {
		t.Fatalf("根本身非联接，ExtraRoots 应空: %v", extra)
	}
	if len(junc) != 2 {
		t.Fatalf("应恰两组映射（jout/jin）: %v", junc)
	}
	if real := junc[normBase(jOut)]; !prefixMatch(normBase(real), normBase(outside)) {
		t.Fatalf("jout 应解析到项目外: %v", junc)
	}
	if real := junc[normBase(jIn)]; !prefixMatch(normBase(real), normBase(realIn)) {
		t.Fatalf("jin 应解析到项目内 real/: %v", junc)
	}

	rf := RulesFile{JunctionMap: junc}
	v := AnalyzeSession("Write", "", jOut+`\x.txt`, "x", proj, proj, "", nil, nil, rf)
	if v.Decision != DecisionDeny || v.Rule != "R-write" || !strings.Contains(v.Reason, "目录联接") {
		t.Fatalf("junction 写穿应 deny R-write（文案含目录联接）: %+v", v)
	}
	// 混合 `\\?\` 前缀形态同判 deny（normalize 剥前缀+替换重判组合面）。
	v2 := AnalyzeSession("Write", "", `\\?\`+jOut+`\x.txt`, "x", proj, proj, "", nil, nil, rf)
	if v2.Decision != DecisionDeny {
		t.Fatalf(`\\?\+junction 写穿应 deny: %+v`, v2)
	}
	// junction 指向项目内：替换后仍项目根内 → 放行。
	v3 := AnalyzeSession("Write", "", jIn+`\y.txt`, "x", proj, proj, "", nil, nil, rf)
	if v3.Decision != DecisionAllow {
		t.Fatalf("junction 指向项目内应放行: %+v", v3)
	}
	// 解析失败 fail-open 对照：零值 rf（无 map）按字面判定 → 文本上项目内
	// =Allow（这正是写穿洞本体——壳层解析失败时保持现状放行，禁升格 deny）。
	v4 := AnalyzeSession("Write", "", jOut+`\x.txt`, "x", proj, proj, "", nil, nil, RulesFile{})
	if v4.Decision != DecisionAllow {
		t.Fatalf("无 map 字面判定应 Allow（现状写穿洞）: %+v", v4)
	}
	// 正常新建文件（父目录存在，无联接）：行为与改动前一致 → 放行。
	v5 := AnalyzeSession("Write", "", filepath.Join(proj, "newfile.txt"), "x", proj, proj, "", nil, nil, rf)
	if v5.Decision != DecisionAllow {
		t.Fatalf("项目内新建文件应放行: %+v", v5)
	}
}
