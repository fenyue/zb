// seedhints_test.go：种子清单契约——H-006（命令面 Docker/VM 用完即关）
// 存在性与字段语义、签名正反例表（查询类不触发/启动类全触发，注入频度
// 可控性全靠签名精确度）、既有 5 条零漂移（On 空=缺省 response 面）、
// MissingSeedHints 按 ID 差集（install 幂等补种消费）。
package guard

import (
	"fmt"
	"regexp"
	"testing"
)

func TestSeedHintsH006DockerVM(t *testing.T) {
	var h6 *Hint
	seeds := SeedHints()
	for i := range seeds {
		if seeds[i].ID == "H-006" {
			h6 = &seeds[i]
			break
		}
	}
	if h6 == nil {
		t.Fatal("种子清单应含 H-006")
	}
	if h6.On != HintOnCommand {
		t.Fatalf("H-006 应为命令面（On=%q），得 %q", HintOnCommand, h6.On)
	}
	if h6.LessonID != nil {
		t.Fatalf("H-006 无据 lesson 禁编造关联，得 %v", *h6.LessonID)
	}
	if !h6.Enabled || h6.Signature == "" || h6.Context == "" {
		t.Fatalf("H-006 字段不完整: %+v", h6)
	}
	re, err := regexp.Compile(h6.Signature)
	if err != nil {
		t.Fatalf("H-006 签名应可编译: %v", err)
	}
	// 正例：启动类全触发（含大小写不敏感——(?i) 由签名自带；含 compose
	// flag 隔断/restart/colima——reviewer P1-3 缺口收口形态）。
	for _, cmd := range []string{
		"docker run -d nginx",
		"docker start web",
		"docker restart web",
		"docker container run alpine sh",
		"docker container start web",
		"docker compose up -d",
		"docker compose -f prod.yml up -d",
		"docker-compose --file x.yml up",
		"docker compose run --rm web env",
		"docker compose start",
		"docker-compose up -d",
		"utmctl start Debian",
		"prlctl start \"Windows 11\"",
		"VBoxManage startvm ubuntu --type headless",
		"colima start",
		"qemu-system-x86_64 -m 2G disk.qcow2",
		"DOCKER RUN alpine probe",
		"Docker Compose Up",
	} {
		if !re.MatchString(cmd) {
			t.Fatalf("正例应触发: %q", cmd)
		}
	}
	// 反例：查询/清理类不触发（纪律注入不得骚扰 docker ps/logs 等只读面，
	// compose 查询子命令与 colima stop 同排除）。
	for _, cmd := range []string{
		"docker ps",
		"docker ps -a",
		"docker logs web",
		"docker images",
		"docker exec -it web sh",
		"docker pull nginx",
		"docker stop web",
		"docker rm web",
		"docker compose down",
		"docker-compose down",
		"docker compose ls",
		"docker compose config",
		"docker compose logs web",
		"docker compose --profile api ps",
		"colima stop",
		"utmctl stop Debian",
		"docker inspect web",
	} {
		if re.MatchString(cmd) {
			t.Fatalf("反例不得触发: %q", cmd)
		}
	}
}

// TestSeedHintsH008H009：2026-09-23 长任务纪律双种子——H-008 长测试输出
// 管道截断→落盘三步法、H-009 pytest 裸全量→并行；均为命令面（On=command）、
// 无据 lesson（nil，禁编造）；正反例表锁定签名精确度（hint 无去重契约，
// 触发必须窄）。正反例清单=计划文件设计定稿节全量（H-008 六正四反、
// H-009 五正四反）。
func TestSeedHintsH008H009(t *testing.T) {
	seeds := SeedHints()
	byID := make(map[string]*Hint, len(seeds))
	for i := range seeds {
		byID[seeds[i].ID] = &seeds[i]
	}
	for _, id := range []string{"H-008", "H-009"} {
		h := byID[id]
		if h == nil {
			t.Fatalf("种子清单应含 %s", id)
		}
		if h.On != HintOnCommand {
			t.Fatalf("%s 应为命令面（On=%q），得 %q", id, HintOnCommand, h.On)
		}
		if h.LessonID != nil {
			t.Fatalf("%s 无据 lesson 禁编造关联，得 %v", id, *h.LessonID)
		}
		if !h.Enabled || h.Signature == "" || h.Context == "" {
			t.Fatalf("%s 字段不完整: %+v", id, h)
		}
		if _, err := regexp.Compile(h.Signature); err != nil {
			t.Fatalf("%s 签名应可编译: %v", id, err)
		}
	}
	// H-008 正例：测试词 + 同行管道截断（含 2>&1 重定向合流形态）。
	r8 := regexp.MustCompile(byID["H-008"].Signature)
	for _, cmd := range []string{
		"go test ./... | tail -5",
		"go test ./... 2>&1 | tail -5",
		"pytest -q | head -40",
		"cargo test 2>&1 | tail -3",
		"make test | tail",
		"npm test | head",
	} {
		if !r8.MatchString(cmd) {
			t.Fatalf("H-008 正例应触发: %q", cmd)
		}
	}
	// H-008 反例：落盘形态（> 断链）、分析阶段 grep、非测试命令的管道。
	for _, cmd := range []string{
		"go test ./... > tmp/a.log 2>&1; echo rc=$?",
		"grep -n FAIL tmp/a.log | head -40",
		"cat x | tail -5",
		"go build ./... | tail",
	} {
		if r8.MatchString(cmd) {
			t.Fatalf("H-008 反例不得触发: %q", cmd)
		}
	}
	// H-009 正例：pytest 裸全量（可选无值 flag 序列直接行尾）。
	r9 := regexp.MustCompile(byID["H-009"].Signature)
	for _, cmd := range []string{
		"pytest",
		"pytest -q",
		"pytest -x -q",
		"python -m pytest",
		"pytest --cov=app",
	} {
		if !r9.MatchString(cmd) {
			t.Fatalf("H-009 正例应触发: %q", cmd)
		}
	}
	// H-009 反例：-n 带值/路径/-k 带值断链（值段不是 flag）、非 pytest 命令。
	// 已知边缘（接受，不入断言）：pytest -n8 粘连误命中、pytest tests/ 漏报。
	for _, cmd := range []string{
		"pytest -n 8",
		"pytest tests/a.py",
		"pytest -k xxx",
		"go test ./...",
	} {
		if r9.MatchString(cmd) {
			t.Fatalf("H-009 反例不得触发: %q", cmd)
		}
	}
}

// TestSeedHintsLegacyZeroDrift：既有种子 On 语义守卫（缺省=response 面、
// H-006 命令面）且总数=清单长度（H-007 之后新增需同步本表）；既有签名/
// 文案零漂移由 reviewer 级 diff 核对背书，本测试不重复逐条断言。
func TestSeedHintsLegacyZeroDrift(t *testing.T) {
	// toolFace=响应面错误文本的实际产出面（reviewer P0：hintMatcher 扩
	// WebFetch|WebSearch 后响应面种子必须设门，防对网页正文/搜索摘要跑
	// 签名）；命令面种子 Tool 留空（签名锚 tool_input.command，网络工具
	// 无该键自然不命中）。固定化防未来误编辑。
	const toolFace = "Bash|Write|Edit|ApplyPatch"
	want := map[string]struct{ on, tool string }{
		"H-001": {"", toolFace}, "H-002": {"", toolFace}, "H-003": {"", toolFace},
		"H-004": {"", toolFace}, "H-005": {"", toolFace},
		"H-006": {HintOnCommand, ""}, "H-007": {"", toolFace},
		// 2026-09-23 长任务纪律双种子：均命令面（H-008 输出截断落盘、
		// H-009 pytest 裸全量并行）。
		"H-008": {HintOnCommand, ""}, "H-009": {HintOnCommand, ""},
		// 2026-09-29 网络工具失败恰时引导：响应面（On 空）+Tool 门控。
		"H-010": {"", "WebFetch|WebSearch"},
		// 2026-10-09 构建与测试增量分层：命令面（Tool 留空）。
		"H-011": {HintOnCommand, ""},
	}
	seeds := SeedHints()
	if len(seeds) != len(want) {
		t.Fatalf("种子应 %d 条，得 %d", len(want), len(seeds))
	}
	for _, h := range seeds {
		w := want[h.ID]
		if h.On != w.on || h.Tool != w.tool {
			t.Fatalf("种子 %s 应 On=%q Tool=%q，得 On=%q Tool=%q", h.ID, w.on, w.tool, h.On, h.Tool)
		}
	}
	if len(SeedHints()) != len(seeds) { // 每次调用新切片，防指针交叉
		t.Fatal("SeedHints 每次调用应返回等长新切片")
	}
}

// TestMissingSeedHints：按 ID 差集——全量在场=空；缺号补齐；ID 在场即
// 不补（disable 态不复活）；自定义条目不干扰差集。
func TestMissingSeedHints(t *testing.T) {
	seeds := SeedHints()
	if missing := MissingSeedHints(RulesFile{Hints: seeds}); len(missing) != 0 {
		t.Fatalf("全量在场差集应空，得 %d 条", len(missing))
	}
	// 旧版文件（缺最后新增种子）：差集恰补该条（H-011 为命令面 Tool 留空）。
	old := RulesFile{Hints: seeds[:len(seeds)-1]}
	missing := MissingSeedHints(old)
	if len(missing) != 1 || missing[0].ID != "H-011" || missing[0].Tool != "" || missing[0].On != HintOnCommand {
		t.Fatalf("旧版文件应补 H-011（命令面），得 %+v", missing)
	}
	// disable 态：ID 在场（Enabled=false）即不补不复活。
	disabled := RulesFile{Hints: append([]Hint{}, seeds...)}
	for i := range disabled.Hints {
		if disabled.Hints[i].ID == "H-006" {
			disabled.Hints[i].Enabled = false
		}
	}
	if missing := MissingSeedHints(disabled); len(missing) != 0 {
		t.Fatalf("disable 态 ID 在场不应复活，得 %d 条", len(missing))
	}
	// 自定义条目混入不影响差集口径。
	custom := RulesFile{Hints: append(append([]Hint{}, old.Hints...),
		Hint{ID: "H-900", Signature: "x", Context: "自定义", Enabled: true})}
	if missing := MissingSeedHints(custom); len(missing) != 1 || missing[0].ID != "H-011" {
		t.Fatalf("自定义条目不应干扰差集，得 %+v", missing)
	}
}

// TestSeedHintsH010：2026-09-29 网络工具失败恰时引导种子——响应面（On 空）
// +Tool 门控（WebFetch|WebSearch 竖线多值，判面 HintToolAllowed）；无据
// lesson（nil）；正例=db 实测五族失败形态全触发，反例=正常网页正文不触发
// （成功误命中=每抓一页恒税）。工具名隔离（run_script 等不命中）在
// cmd/zb hintRun 层另测（TestHintRunToolGate）。
func TestSeedHintsH010(t *testing.T) {
	var h10 *Hint
	seeds := SeedHints()
	for i := range seeds {
		if seeds[i].ID == "H-010" {
			h10 = &seeds[i]
			break
		}
	}
	if h10 == nil {
		t.Fatal("种子清单应含 H-010")
	}
	if h10.On != "" {
		t.Fatalf("H-010 应为响应面（On 空），得 %q", h10.On)
	}
	if h10.Tool != "WebFetch|WebSearch" {
		t.Fatalf("H-010 Tool 应为 WebFetch|WebSearch，得 %q", h10.Tool)
	}
	if h10.LessonID != nil {
		t.Fatalf("H-010 无据 lesson 禁编造关联，得 %v", *h10.LessonID)
	}
	if !h10.Enabled || h10.Signature == "" || h10.Context == "" {
		t.Fatalf("H-010 字段不完整: %+v", h10)
	}
	re, err := regexp.Compile(h10.Signature)
	if err != nil {
		t.Fatalf("H-010 签名应可编译: %v", err)
	}
	// 正例：db 实测五族失败形态（P1-1 收紧后：fetch failed 带冒号、
	// 并发超限取完整错误格式）。
	for _, resp := range []string{
		"Tool execution timed out after 30000ms",
		"fetch failed: connect ECONNRESET 1.2.3.4:443",
		"Unsupported WebFetch content type: application/pdf",
		"APIError: user concurrency limit exceeded",
		"Request failed with ECONNRESET",
	} {
		if !re.MatchString(resp) {
			t.Fatalf("H-010 正例应触发: %q", resp)
		}
	}
	// 反例：正常网页/搜索结果正文（成功 response 不得误命中；含搜索
	// query 回显的裸词形态——收紧后冒号后缀才是错误格式，裸词不命中）。
	for _, resp := range []string{
		"Welcome to the documentation — a guide to fetching pages efficiently.",
		"The tool execution guide covers best practices for observability.",
		"This chapter discusses concurrency limits in database design.",
		"<html><body><h1>Example Domain</h1><p>This domain is for use in examples.</p></body></html>",
		"Search results for \"fetch failed troubleshooting\" — 10 pages of guides",
	} {
		if re.MatchString(resp) {
			t.Fatalf("H-010 反例不得触发: %q", resp)
		}
	}
	// Tool 门控判面：两工具名放行、其他工具名与空名不放行。
	if !HintToolAllowed(h10.Tool, "WebFetch") || !HintToolAllowed(h10.Tool, "WebSearch") {
		t.Fatal("WebFetch/WebSearch 应放行")
	}
	if HintToolAllowed(h10.Tool, "run_script") || HintToolAllowed(h10.Tool, "Bash") || HintToolAllowed(h10.Tool, "") {
		t.Fatal("集合外工具名/空名不得放行")
	}
	// 空段防御（P2）：尾/首竖线的空段不参与等值匹配。
	if !HintToolAllowed("WebFetch|", "WebFetch") || HintToolAllowed("WebFetch|", "") {
		t.Fatal("空段应跳过（WebFetch 放行、空名不放行）")
	}
	// 空串 Tool=不设限（既有命令面种子语义不回归）。
	if !HintToolAllowed("", "Anything") {
		t.Fatal("空 Tool 应不设限")
	}
}

// TestSeedHintsH004RealTexts：H-004 签名修正（2026-11-26）——ZCode 真实失败
// 文本两种形态经真实匹配入口（SaveRules→LoadRules 预编译→MatchHintOn，与
// hintRun 同链）必须命中 H-004。回归面：初版签名 `not read yet` 对「File has
// not been read yet」不命中（not 与 read 之间隔着 been），而它是该类失败的
// 最大头。正例=ZCode db tool_usage.error_message 原样两种形态；反例=形近
// 语义无关文本与同工具的其他真实失败文本（hint 无去重契约，触发必须窄）。
func TestSeedHintsH004RealTexts(t *testing.T) {
	dataRoot := t.TempDir()
	if err := SaveRules(dataRoot, RulesFile{Hints: SeedHints()}); err != nil {
		t.Fatal(err)
	}
	rf, err := LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	var h4 Hint
	for _, h := range rf.Hints {
		if h.ID == "H-004" {
			h4 = h
		}
	}
	if h4.Signature == "" || !h4.Enabled || h4.On != "" {
		t.Fatalf("H-004 应为启用的响应面种子，得 %+v", h4)
	}
	// 门控未随签名改动：Edit/Write（失败文本的实际产出面）放行，门外工具拦。
	if !HintToolAllowed(h4.Tool, "Edit") || !HintToolAllowed(h4.Tool, "Write") ||
		HintToolAllowed(h4.Tool, "WebFetch") {
		t.Fatalf("H-004 门控应放行 Edit/Write 且拦 WebFetch，得 Tool=%q", h4.Tool)
	}
	check := func(entry, resp string, wantHit bool) {
		t.Helper()
		h, ok := MatchHintOn(rf, resp, "")
		t.Logf("%s | 输入=%q | 期望=%v | 实际=hit=%v id=%q", entry, resp, wantHit, ok, h.ID)
		if ok != wantHit || (wantHit && h.ID != "H-004") {
			t.Errorf("%s: 输入 %q 期望 hit=%v（命中则 H-004），得 hit=%v id=%q",
				entry, resp, wantHit, ok, h.ID)
		}
	}
	// 正例：任务指定两条 + 库内完整原文一条。
	positives := []string{
		"File has not been read yet. Read it first before writing to it.",
		"File has been modified since read",
		"File has been modified since read, either by the user or by a linter. Read it again before attempting to write it.",
	}
	for i, resp := range positives {
		check(fmt.Sprintf("正例%d", i+1), resp, true)
	}
	// 反例：形近语义无关三条 + 同工具其他真实失败文本两条（不得被任何
	// 种子命中）。
	negatives := []string{
		"File is not readable",
		"has already been read",
		"not a directory",
		"No changes to make: old_string and new_string are exactly the same.",
		"File does not exist. Note: your current working directory is F:\\code\\proj.",
	}
	for i, resp := range negatives {
		check(fmt.Sprintf("反例%d", i+1), resp, false)
	}
	// 回归面：初版签名对最大头形态不命中（修正动机），对次形态命中。
	oldSig := regexp.MustCompile(`not read yet|modified since read`)
	if oldSig.MatchString(positives[0]) || !oldSig.MatchString(positives[1]) {
		t.Fatal("初版签名预期：对「has not been read yet」不命中、对「modified since read」命中")
	}
}

// TestStaleSeedHints：签名升级判定面——enabled 条目五字段（Signature/
// Context/On/Tool/LessonID）任一漂移即列升级；一致/缺 ID（missing 职责）/
// disabled（用户意图优先）不列；返回的是种子终版值。
func TestStaleSeedHints(t *testing.T) {
	seeds := SeedHints()
	byID := make(map[string]Hint, len(seeds))
	for _, s := range seeds {
		byID[s.ID] = s
	}
	mk := func(mutate func(*Hint)) RulesFile {
		var hints []Hint
		for _, s := range seeds {
			h := s
			mutate(&h)
			hints = append(hints, h)
		}
		return RulesFile{Hints: hints}
	}

	cases := []struct {
		name   string
		rf     RulesFile
		wantID string // 期望列入升级的条目 ID；"" = 空
	}{
		{"全一致不升级", mk(func(*Hint) {}), ""},
		{"签名漂移升级", mk(func(h *Hint) {
			if h.ID == "H-006" {
				h.Signature = "old-sig"
			}
		}), "H-006"},
		{"文案漂移升级", mk(func(h *Hint) {
			if h.ID == "H-002" {
				h.Context = "旧文案"
			}
		}), "H-002"},
		{"匹配面漂移升级", mk(func(h *Hint) {
			if h.ID == "H-006" {
				h.On = "" // on=command 丢失退化为响应面
			}
		}), "H-006"},
		// 教训：禁 *h.LessonID=999 式解引用写——h := s 拷贝的是指针本身，
		// 底层 int 与 seeds 共享，写穿会污染其他 case 的共享底层数组。
		{"lesson 指针漂移升级", mk(func(h *Hint) {
			if h.ID == "H-001" && h.LessonID != nil {
				v := 999
				h.LessonID = &v
			}
		}), "H-001"},
		{"lesson nil 化漂移升级", mk(func(h *Hint) {
			if h.ID == "H-004" {
				h.LessonID = nil
			}
		}), "H-004"},
		{"disabled 不升级", mk(func(h *Hint) {
			if h.ID == "H-006" {
				h.Enabled = false
				h.Signature = "old-sig"
			}
		}), ""},
	}
	for _, c := range cases {
		got := StaleSeedHints(c.rf)
		if c.wantID == "" {
			if len(got) != 0 {
				t.Fatalf("%s: 期望零升级，得 %+v", c.name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].ID != c.wantID {
			t.Fatalf("%s: 期望仅 %s，得 %+v", c.name, c.wantID, got)
		}
		// 禁结构体 == 断言：LessonID 是指针字段，两次 SeedHints() 实例
		// 地址必不等——按值语义逐字段比较（同上教训的姊妹坑）。
		if want := byID[c.wantID]; got[0].Signature != want.Signature ||
			got[0].Context != want.Context || got[0].On != want.On ||
			!lessonIDEqual(got[0].LessonID, want.LessonID) {
			t.Fatalf("%s: 应返回种子终版值，得 %+v", c.name, got[0])
		}
	}
}

// TestSeedHintsH011：2026-10-09 构建/测试增量分层种子——命令面
// （On=command）、无据 lesson（nil，禁编造）；正例=全量重建/clean 簇四
// 形态（cargo clean / go clean -cache|-testcache / rm -r[f] build 目录
// 与 cmake 双向顺序 / ctest 裸全量），反例=增量形态与日常测试命令不触发
// （hint 无去重契约，触发必须窄；反例含 H-008/H-009 的正词形 go test/
// cargo test/pytest——验证命令面错开，防同命令双注入）。
func TestSeedHintsH011(t *testing.T) {
	var h11 *Hint
	seeds := SeedHints()
	for i := range seeds {
		if seeds[i].ID == "H-011" {
			h11 = &seeds[i]
			break
		}
	}
	if h11 == nil {
		t.Fatal("种子清单应含 H-011")
	}
	if h11.On != HintOnCommand {
		t.Fatalf("H-011 应为命令面（On=%q），得 %q", HintOnCommand, h11.On)
	}
	if h11.LessonID != nil {
		t.Fatalf("H-011 无据 lesson 禁编造关联，得 %v", *h11.LessonID)
	}
	if !h11.Enabled || h11.Signature == "" || h11.Context == "" {
		t.Fatalf("H-011 字段不完整: %+v", h11)
	}
	re, err := regexp.Compile(h11.Signature)
	if err != nil {
		t.Fatalf("H-011 签名应可编译: %v", err)
	}
	// 正例：全量重建/clean 簇（含 cmake 在前的反向顺序与 -r 短形；
	// 已知边缘：ctest -j8 粘连误命中，接受不入断言——同 H-009）。
	// 二轮补：命令位锚定的真实形态——分隔符后/then 后/多行命令。
	for _, cmd := range []string{
		"cargo clean",
		"go clean -testcache",
		"go clean -cache",
		"rm -rf build && cmake ..",
		"rm -r build; cmake -S . -B build",
		"cmake .. && rm -rf build",
		"ctest",
		"ctest --output-on-failure",
		"cd app && cargo clean",
		"make prep; go clean -cache",
		"if [ -d target ]; then cargo clean; fi",
		"cd app\ncargo clean",
	} {
		if !re.MatchString(cmd) {
			t.Fatalf("H-011 正例应触发: %q", cmd)
		}
	}
	// 反例：增量/定向形态（go clean -modcache 是依赖缓存非测试缓存，
	// rm 无 cmake 重建段、cmake --build 增量编译不拦）。
	// 二轮补：命令参数文本含触发词字面量不触发（2026-10-09 commit
	// message 含「cargo clean」误触发实证——引号内文本中段无命令位锚）。
	for _, cmd := range []string{
		"go test ./...",
		"go build ./...",
		"cargo test",
		"cargo build",
		"pytest -q",
		"ctest -R foo -j 8",
		"go clean -modcache",
		"rm -rf tmp/",
		"cmake --build build",
		`git commit -m "docs: cargo clean 分支命令面说明"`,
		"git commit -m 'fix: go clean -testcache 漂移排查'",
		"echo 先跑 cargo clean 再重建",
		`grep -n "cargo clean" README.md`,
		`git commit -m "note: ctest 裸跑与 rm -rf build"`,
	} {
		if re.MatchString(cmd) {
			t.Fatalf("H-011 反例不得触发: %q", cmd)
		}
	}
}
