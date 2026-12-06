// seedhints.go：hint 恰时注入种子清单（A8 设计定稿 4 起 5 条签名，H-006
// 命令面扩容）。独立文件归属乙侧（rulesfile.go 是甲侧活跃文件，禁碰——种子
// 清单与载体读写解耦，两侧可独立演化）。
//
// 消费面（按现场代码实况，无独立骨架函数）：①install 装机时 <数据根>/
// guard-rules.json 不存在 → 写入含种子的骨架，存在 → 按 ID 差集补种
// （cliops/install.go）；②serve POST /api/guard/rules 首建骨架
// （httpapi/guardrules.go 两处）；③CLI zb rule add / rule allow add 首建
// 骨架（cmd/zb/main.go cmdRuleAdd/cmdRuleAllowAdd 内联消费本清单）。
//
// 文案契约（A8.4）：一句根因+正确模式+`zb query <关键词>` 指针；
// lesson_id 只在有据编号时给（计划文件点名：#166/#158），无据为 nil
// （禁编造关联——教训编号伪造会污染 bump 闭环）。
package guard

// SeedHints 返回种子 hint 清单（调用方只读使用，修改自身副本不影响本
// 清单；每次调用返回新切片+新 LessonID 指针，防多调用方共享指针意外
// 交叉写）。
func SeedHints() []Hint {
	hintIDs := []struct {
		id        string
		signature string
		context   string
		lesson    *int
		on        string
		tool      string
	}{
		// 响应面种子（On 空）一律带 Tool=Bash|Write|Edit|ApplyPatch 门控
		//（2026-09-29 reviewer P0）：hintMatcher 扩 WebFetch|WebSearch 后，
		// 不设门的响应面签名会对网页正文/搜索摘要跑匹配——WebSearch 搜
		// "no such column sqlite"（高频行为）会让 H-001 命中成功搜索现场。
		// 门内四名=错误文本的实际产出面（与 hintMatcher 值相同是当前实证
		// 巧合，非语义耦合）；命令面种子（On=command）Tool 留空=不限——
		// 其签名锚 tool_input.command，WebFetch/WebSearch 无该键自然不命中。
		// 旧机升级：StaleSeedHints 已含 Tool 比对，install 自动原位升级。
		{"H-001", "no such column",
			"SQL 列名须用表别名限定（FROM entry e 后用 e.name，禁裸列名）。zb query --kind lesson --q \"no such column\" 查看正确模式。", ref(166), "", "Bash|Write|Edit|ApplyPatch"},
		{"H-002", "Access is denied",
			"Windows 并发占用（rename/删除被句柄挡）：先确认目标无进程占用再重试，禁循环重试。zb query --kind lesson --q \"Access is denied\" 查看正确模式。", nil, "", "Bash|Write|Edit|ApplyPatch"},
		{"H-003", `UnicodeDecodeError|gbk`,
			"Windows Python 默认 GBK：命令行加 -X utf8（python -I 隔离模式隐含 -E 会忽略 PYTHONUTF8 环境变量，环境变量方式对 -I 无效）。zb query --kind lesson --q \"PYTHONUTF8\" 查看正确模式。", nil, "", "Bash|Write|Edit|ApplyPatch"},
		// H-004 签名修正（2026-11-26）：ZCode 真实失败文本两种形态——"File has
		// not been read yet. Read it first before writing to it." 与 "File has
		// been modified since read, either by the user or by a linter. ..."。
		// 初版 `not read yet` 对前者不命中（not 与 read 之间隔着 been），而它
		// 是该类失败的最大头（ZCode db tool_usage 实测 248 vs 128 行）——修正
		// 前对最常见形态一次提示都没有。"(been )?" 两形态兼顾且保留旧写法
		// （零成本）；旧机规则文件由 install 经 StaleSeedHints 比对「是否等于
		// 当前种子」自动原位升级，不依赖历史旧值登记表。Context/Tool 未动。
		{"H-004", `not (been )?read yet|modified since read`,
			"Edit 前置读红线：目标文件未 Read 或已被并发写，先重新 Read 目标窗口再改锚点，禁凭记忆原样重试。zb query --kind lesson --q \"modified since read\" 查看正确模式。", ref(158), "", "Bash|Write|Edit|ApplyPatch"},
		{"H-005", "String to replace not found",
			"Edit 锚点失效（old_string 与文件现状不符）：先 Read 目标窗口核对锚点再改，禁凭记忆原样重试。zb query --kind lesson --q \"String to replace not found\" 查看正确模式。", nil, "", "Bash|Write|Edit|ApplyPatch"},
		// H-006 命令面（On=command）：docker run 的 tool_response 只是容器
		// hash 无法鉴别，签名锚定 tool_input.command；(?i) 自带大小写不敏感
		// （既有 5 条为大小写敏感语义，互不干涉）；查询/清理类（ps/logs/
		// images/exec/down）显式排除——注入频度可控性全靠签名精确度（hint
		// 无去重契约）。compose 的 -f/--file/--profile 隔断形态由 flag 参数段
		// （-{1,2}[a-z-]+\s+\S+\s+）* 吸收（`compose -f prod.yml up` 不漏）；
		// colima=Mac 常见 Docker VM 后端。
		{"H-006", `(?i)\bdocker(\s+container)?\s+(run|start|restart)\b|\bdocker\s+compose\s+(-{1,2}[a-z-]+\s+\S+\s+)*(up|run|start|restart)\b|\bdocker-compose\s+(-{1,2}[a-z-]+\s+\S+\s+)*(up|run|start|restart)\b|\bcolima\s+start\b|\butmctl\s+start\b|\bprlctl\s+start\b|\bvboxmanage\s+startvm\b|\bqemu-system`,
			"Docker/VM 用完即关（硬纪律）：容器 stop+rm、compose down、VM 关机；会话收尾自查 docker ps 与 VM 运行列表，禁止残留运行态（Docker Desktop/qemu 进程挂着也算）；非自己启动的一律不碰，确需保留显式告知用户。", nil, HintOnCommand, ""},
		// H-007 响应面：网络失败签名（curl/wget/git/go get 通用错误族）。
		// 外网不可达的标准解=回退链，别原样重试（WebFetch ECONNRESET 禁重试
		// 同源教训）；梯子端口 7890 不一定在——net_fetch 自动探测，手动等价
		// curl -x（连不上立即错，不会拖满超时）。
		{"H-007", `(?i)connection timed out|connection reset|connection refused|failed to connect|could not resolve host|network is unreachable|tls handshake|ssl connection|curl: \(7\)|curl: \(28\)|curl: \(35\)|curl: \(56\)|fatal: unable to access`,
			"外网不可达禁原样重试：优先 mcp__zb__net_fetch（一次调用自动走 直连→本地梯子 127.0.0.1:7890→国内镜像 回退链，tried 数组透明）；手动等价 curl -x http://127.0.0.1:7890（梯子没开会立即报连接拒绝）；常用镜像：GitHub→gh-proxy.com、pypi→mirrors.aliyun.com/pypi、Go→goproxy.cn、npm→registry.npmmirror.com、HF→hf-mirror.com（可编辑 <数据根>/net-mirror.json）。", nil, "", "Bash|Write|Edit|ApplyPatch"},
		// H-008 命令面（2026-09-23 长任务落盘纪律）：测试词 + 同行管道截断
		// （tail/head）——失败细节已丢，全量重跑再烧一遍时间。中间段 [^>\n|]
		// 排除 >（落盘形态不误触）与 |（多级管道），放行 2>&1/2>&2 字面片段；
		// 禁跨行（防多行复合命令误串）。无据 lesson，nil。
		{"H-008", `(?i)\b(go\s+test|pytest|python\s+-m\s+pytest|cargo\s+test|make\s+(?:test|check)|npm\s+test)\b(?:[^>\n|]|2>&[12])*\|\s*(?:tail|head)\b`,
			"长测试输出被管道截断，失败细节已丢失——勿直接全量重跑。改落盘三步法：① <测试命令> > tmp/test-<YYYYMMDD-HHMMSS>.log 2>&1（rc 独立成步直采，禁管道后取 $?）；② grep -n 'FAIL' <日志> | head -40 拿失败清单+行号；③ sed -n '<起>,<止>p' <日志> 只取失败上下文回灌（≤30 行）。分析只读日志文件；确需重跑时用增量形态（-run 指定失败用例/单包 -count=1）禁全量重跑。短命令管道截断不受限。", nil, HintOnCommand, ""},
		// H-009 命令面（2026-09-23 并行纪律）：pytest 裸全量串行——RE2 无
		// lookaround 判不了「缺 -n」，改结尾锚定：pytest 后只跟无值 flag 序列
		// 直接行尾=裸全量（-n 8 的值 8 断链、tests/a.py 路径断链、-k xxx 带
		// 值断链均不命中）。已知边缘：-n8 粘连误命中、pytest tests/ 子集漏报
		// （均接受，见 task/2026-09-23 计划设计定稿）。无据 lesson，nil。
		{"H-009", `(?m)^(?:python\s+-m\s+)?pytest(?:\s+-{1,2}[\w=-]+)*\s*$`,
			"全量 pytest 串行跑长任务，本机 16 核可并行缩短数倍：pytest -n 8~10（pytest-xdist，未装先 pip install pytest-xdist；测试间共享状态/端口冲突先抽查可并行性再上量）。其他长任务同理：go test 包级默认并行（-p=GOMAXPROCS，包内慢用例补 t.Parallel() 后 -parallel N）；make -j；矩阵批处理 xargs -P N 分片——并行分片输出各自独立文件防交错，最后 grep 汇总。", nil, HintOnCommand, ""},
		// H-010 响应面+工具门控（2026-09-29 网络工具恰时引导）：WebFetch/
		// WebSearch 失败形态五族（db 实测：客户端工具超时/ECONNRESET/底层
		// fetch failed:/内容类型拒绝/账号并发超限），正常网页正文出现概率≈0
		// 防成功误命中；Tool=WebFetch|WebSearch 门控防 Bash/run_script 的
		// 同款超时 response 误触发（对 web_reader 全库 0 调用的对症手段——
		// 把禁原样重试纪律从上下文提到失败现场）。签名收紧（reviewer P1-1）：
		// "fetch failed:" 带冒号（客户端错误格式实测全带冒号后缀，搜索
		// query 回显是裸词形态不命中）；"user concurrency limit exceeded"
		// 取完整错误格式。lesson nil：#354/#181 属 toolchain/zcode 分片，
		// 与 H-007 网络失败同口径不硬关联（禁编造）。
		{"H-010", `Tool execution timed out after|ECONNRESET|fetch failed:|Unsupported WebFetch content type|user concurrency limit exceeded`,
			"网页抓取/搜索失败禁对同一目标原样重试（#354/#181）：网页换 mcp__web_reader__webReader（超时可配）；文件下载用 curl 或 mcp__zb__net_fetch（自动镜像回退）；搜索换 tavily skill。", nil, "", "WebFetch|WebSearch"},
		// H-011 命令面（2026-10-09 构建/测试增量分层纪律，对应全局
		// AGENTS.md「构建与测试增量分层」节）：迭代期全量重建/clean 簇——
		// cargo clean；go clean -cache/-testcache（-modcache 不命中：cache
		// 前须是 '-' 字面）；rm -r[f] build 目录 + cmake 双向顺序重建；
		// ctest 裸全量。与 H-008（测试词+管道截断）/H-009（pytest 裸全量）
		// 命令面错开防同命令双注入。RE2 无 lookaround 判不了「ctest 缺
		// -R/-j」：取 H-009 同款结尾锚定（-R foo/-j 8 值段断链不命中；
		// 已知边缘 -j8 粘连误命中，接受）。二轮（同日）：命令位锚定
		// ^|[;&\n]|then|else 后的命令起始位置才触发——commit message/
		// echo/grep 参数文本含触发词字面量不再误报（当日 commit message
		// 含「cargo clean」实证误触发）；已知漏报接受：bash -c "cargo
		// clean"（引号前无锚）、$(cargo clean)（括号非锚）、消息文本恰含
		// 「; cargo clean」。(?i) 大小写变体同拦。无据 lesson，nil。
		{"H-011", `(?i)(?:(?:^|[\n;&|])|\b(?:then|else)\b)[ \t]*cargo\s+clean\b|(?:(?:^|[\n;&|])|\b(?:then|else)\b)[ \t]*go\s+clean\b[^&|;\n]*-(?:cache|testcache)\b|(?:(?:^|[\n;&|])|\b(?:then|else)\b)[ \t]*rm\s+[^&|;\n]*-rf?\s+\S*build\b[^&|;\n]*(?:&&|;)\s*[^&|;\n]*\bcmake\b|(?:(?:^|[\n;&|])|\b(?:then|else)\b)[ \t]*cmake\b[^&|;\n]*(?:&&|;)\s*[^&|;\n]*\brm\s+[^&|;\n]*-rf?\s+\S*build\b|(?m)(?:(?:^|[\n;&|])|\b(?:then|else)\b)[ \t]*ctest(?:\s+-{1,2}[\w=-]+)*\s*$`,
			"迭代期增量优先：全量重建/clean 仅限构建系统或依赖变更、缓存漂移排查；测试缩窄受影响包+反向依赖闭包；全量留给提交/发布前或累计阈值触发（全局 AGENTS.md 构建与测试增量分层）。", nil, HintOnCommand, ""},
	}
	out := make([]Hint, 0, len(hintIDs))
	for _, h := range hintIDs {
		lesson := (*int)(nil)
		if h.lesson != nil {
			v := *h.lesson
			lesson = &v
		}
		out = append(out, Hint{
			ID: h.id, Signature: h.signature, Context: h.context,
			LessonID: lesson, Enabled: true, On: h.on, Tool: h.tool,
		})
	}
	return out
}

// MissingSeedHints 返回现有规则文件缺失的种子条目（按 ID 差集，install
// 幂等补种消费）。ID 已在文件即不补——尊重用户 Enabled=false 的 disable
// 态；物理删除的种子升级时会复活=按 ID 差集的文档化语义（种子是系统级
// 纪律提醒）。调用方追加到 hints 尾部后必须走 SaveRules 单一写入口。
func MissingSeedHints(rf RulesFile) []Hint {
	have := make(map[string]struct{}, len(rf.Hints))
	for i := range rf.Hints {
		have[rf.Hints[i].ID] = struct{}{}
	}
	var missing []Hint
	for _, s := range SeedHints() {
		if _, ok := have[s.ID]; !ok {
			missing = append(missing, s)
		}
	}
	return missing
}

// StaleSeedHints 返回已存在且 Enabled、但内容与代码种子漂移的种子终版条目
// （install 签名升级消费）。背景：2026-09-21 污染事故实证——中间版 H-006 被
// 提前种进数据根后，按 ID 差集的补种永不自愈（只补缺不更新），旧签名固化。
// 边界与 MissingSeedHints 对齐：只碰种子拥有的 ID；Enabled=false 的条目不
// 升级不改写（用户 disable 态优先，同"disable 不复活"立场）；比较
// Signature/Context/On/Tool/LessonID 五字段（Enabled 不比较——false 已被
// 排除；H-010 起 Tool 入比对集合，门控值漂移同样触发原位升级）。
func StaleSeedHints(rf RulesFile) []Hint {
	have := make(map[string]Hint, len(rf.Hints))
	for i := range rf.Hints {
		have[rf.Hints[i].ID] = rf.Hints[i]
	}
	var stale []Hint
	for _, s := range SeedHints() {
		cur, ok := have[s.ID]
		if !ok || !cur.Enabled {
			continue
		}
		if cur.Signature != s.Signature || cur.Context != s.Context ||
			cur.On != s.On || cur.Tool != s.Tool || !lessonIDEqual(cur.LessonID, s.LessonID) {
			stale = append(stale, s)
		}
	}
	return stale
}

// lessonIDEqual 判等两个可 nil 的 lesson 指针（nil 与非 nil 不等）。
func lessonIDEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ref 是 lesson 编号的取址辅助（字面量取址不直接支持 *int 表达式）。
func ref(n int) *int { return &n }
