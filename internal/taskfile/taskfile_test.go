// taskfile 包单测：v2 计划格式解析的字段、节状态机与 Problems 契约。
package taskfile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func docText(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func TestParseStringFullDoc(t *testing.T) {
	content := docText(
		"# 示例计划（功能验收由文档标题不算）",
		"",
		"## 需求点（验收条目的唯一来源；用户没写的由模型补，并标明来源）",
		"",
		"- [ ] R1 登录接口返回 200（来源：用户原话「登录要能通」）",
		"- [ ] R2 失败返回 401（来源：模型解读-待确认）",
		"- [ ] R3 支持超时重试 (来源：用户原话「三秒超时」)",
		"- [ ] R4 日志落盘",
		"- [ ] R5 限流生效（来源：模型补充）",
		"- [ ] R6 退出码为 0（来源：用户原话「别挂」）",
		"- [ ] R7 文档同步 (来源：模型解读)",
		"",
		"## 验收标准（功能条目由 `zb task verify` 重跑，不采信子代理自述）",
		"",
		"### 功能验收（做成之后能看到什么；一条一项）",
		"",
		"- A1 直译 R1：登录返回 200",
		"  验：[auto] `curl -s localhost/login` → rc=0 且 contains \"200\"；lacks \"error\"",
		"- A2 存疑 R2, R3：失败分支",
		"  验：[auto] `echo 401`",
		"- A3 补充 -：可选埋点",
		"  验：[manual] 人工检查埋点上报",
		"",
		"### 回归保障（旧功能没坏；一条带过）",
		"",
		"1. `go test ./...` → rc=0",
	)
	d := ParseString(content)
	if !d.HasReqSection || !d.HasFuncSection || !d.HasRegression {
		t.Fatalf("节存在标志不符: req=%v func=%v regress=%v", d.HasReqSection, d.HasFuncSection, d.HasRegression)
	}
	if len(d.Problems) != 0 {
		t.Fatalf("好文档不应有文件级问题: %v", d.Problems)
	}

	wantReqs := []Requirement{
		{ID: "R1", Text: "登录接口返回 200", Source: "用户原话「登录要能通」", Line: 5},
		{ID: "R2", Text: "失败返回 401", Source: "模型解读-待确认", Line: 6},
		{ID: "R3", Text: "支持超时重试", Source: "用户原话「三秒超时」", Line: 7},
		{ID: "R4", Text: "日志落盘", Source: "", Line: 8},
		{ID: "R5", Text: "限流生效", Source: "模型补充", Line: 9},
		{ID: "R6", Text: "退出码为 0", Source: "用户原话「别挂」", Line: 10},
		{ID: "R7", Text: "文档同步", Source: "模型解读", Line: 11},
	}
	if !reflect.DeepEqual(d.Reqs, wantReqs) {
		t.Fatalf("需求点解析不符:\n got=%#v\nwant=%#v", d.Reqs, wantReqs)
	}
	wantSet := map[string]bool{"R1": true, "R2": true, "R3": true, "R4": true, "R5": true, "R6": true, "R7": true}
	if !reflect.DeepEqual(d.ReqSet(), wantSet) {
		t.Fatalf("ReqSet=%v want %v", d.ReqSet(), wantSet)
	}

	wantItems := []Item{
		{
			ID:     "A1",
			Bucket: BucketDirect,
			Refs:   []string{"R1"},
			Desc:   "登录返回 200",
			Mode:   "auto",
			Cmd:    "curl -s localhost/login",
			Expects: []Expect{
				{Kind: "rc", RC: 0},
				{Kind: "contains", Sub: "200"},
				{Kind: "lacks", Sub: "error"},
			},
			Line: 17,
		},
		{
			ID:      "A2",
			Bucket:  BucketDoubt,
			Refs:    []string{"R2", "R3"},
			Desc:    "失败分支",
			Mode:    "auto",
			Cmd:     "echo 401",
			Expects: []Expect{{Kind: "rc", RC: 0}},
			Line:    19,
		},
		{
			ID:     "A3",
			Bucket: BucketExtra,
			Refs:   nil,
			Desc:   "可选埋点",
			Mode:   "manual",
			Manual: "人工检查埋点上报",
			Line:   21,
		},
	}
	if !reflect.DeepEqual(d.Items, wantItems) {
		t.Fatalf("条目解析不符:\n got=%#v\nwant=%#v", d.Items, wantItems)
	}
}

func TestParseStringCRLF(t *testing.T) {
	lines := []string{
		"# 标题",
		"",
		"## 需求点",
		"- [ ] R1 功能（来源：用户）",
		"",
		"## 功能验收",
		"- A1 直译 R1：做成了",
		"  验：[auto] `echo ok` → contains \"ok\"",
	}
	d := ParseString(strings.Join(lines, "\r\n") + "\r\n")
	if len(d.Reqs) != 1 || len(d.Items) != 1 {
		t.Fatalf("CRLF 文档解析数量不符: reqs=%d items=%d problems=%v", len(d.Reqs), len(d.Items), d.Problems)
	}
	r := d.Reqs[0]
	if r.ID != "R1" || r.Text != "功能" || r.Source != "用户" || r.Line != 4 {
		t.Fatalf("需求点字段不符: %#v", r)
	}
	it := d.Items[0]
	if it.ID != "A1" || it.Line != 7 || it.Cmd != "echo ok" || len(it.Problems) != 0 {
		t.Fatalf("条目字段不符: %#v", it)
	}
	if !reflect.DeepEqual(it.Expects, []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "ok"}}) {
		t.Fatalf("期望不符: %#v", it.Expects)
	}
	if strings.ContainsAny(r.Text+r.Source+it.Desc+it.Cmd, "\r") {
		t.Fatal("字段残留 CR")
	}
}

func TestParseStringBOM(t *testing.T) {
	d := ParseString("\ufeff" + docText(
		"## 需求点",
		"- [ ] R1 做A",
		"## 功能验收",
		"- A1 直译 R1：做成了",
		"  验：[manual] 人工确认",
	))
	if !d.HasReqSection || !d.HasFuncSection {
		t.Fatalf("BOM 后节未被识别: req=%v func=%v", d.HasReqSection, d.HasFuncSection)
	}
	if len(d.Reqs) != 1 || len(d.Items) != 1 || len(d.Problems) != 0 {
		t.Fatalf("BOM 后解析结果不符: reqs=%d items=%d problems=%v", len(d.Reqs), len(d.Items), d.Problems)
	}
}

func TestParseFencedIgnored(t *testing.T) {
	d := ParseString(docText(
		"# 计划",
		"## 需求点",
		"- [ ] R1 真正需求",
		"```markdown",
		"- [ ] R9 围栏内需求",
		"## 功能验收",
		"- A9 直译 R9：围栏内条目",
		"  验：[manual] 围栏内说明",
		"```",
		"- [ ] R2 第二条需求",
		"",
		"## 功能验收",
		"- A1 直译 R1：真条目",
		"  验：[manual] 真说明",
	))
	if len(d.Reqs) != 2 || d.Reqs[0].ID != "R1" || d.Reqs[1].ID != "R2" {
		t.Fatalf("围栏内需求被误解析: %#v", d.Reqs)
	}
	if len(d.Items) != 1 || d.Items[0].ID != "A1" {
		t.Fatalf("围栏内条目被误解析: %#v", d.Items)
	}
	if len(d.Problems) != 0 {
		t.Fatalf("围栏内容不应产生问题: %v", d.Problems)
	}
}

func TestParseSectionRules(t *testing.T) {
	cases := []struct {
		name         string
		lines        []string
		wantReq      bool
		wantFunc     bool
		wantRegress  bool
		wantItems    int
		wantProblems int
	}{
		{
			name: "一级标题含功能验收不识别节",
			lines: []string{
				"# 功能验收（文档标题）",
				"- A1 直译 R1：不会被解析",
				"  验：[manual] x",
			},
			wantProblems: 0,
		},
		{
			name: "四级标题继承当前节",
			lines: []string{
				"## 功能验收",
				"#### 补充说明（需求点 回归保障 只是四级标题）",
				"- A1 直译 R1：做成了",
				"  验：[manual] 人工确认",
			},
			wantFunc:  true,
			wantItems: 1,
		},
		{
			name: "验收标准下三级功能验收条目可解析",
			lines: []string{
				"## 验收标准",
				"### 功能验收（做成之后能看到什么；一条一项）",
				"- A1 直译 R1：做成了",
				"  验：[auto] `echo ok` → rc=0",
			},
			wantFunc:  true,
			wantItems: 1,
		},
		{
			name: "验收标准含功能条目字样不切功能验收节",
			lines: []string{
				"## 验收标准（功能条目由 `zb task verify` 重跑，不采信子代理自述）",
				"- 普通说明行（不是验收条目）",
				"### 功能验收（做成之后能看到什么）",
				"- A1 直译 R1：做成了",
				"  验：[manual] 人工确认",
			},
			wantFunc:  true,
			wantItems: 1,
		},
		{
			name: "模板嵌套标题置位功能验收与回归保障",
			lines: []string{
				"## 验收标准（功能条目由 `zb task verify` 重跑，不采信子代理自述）",
				"### 功能验收（做成之后能看到什么）",
				"- A1 直译 R1：做成了",
				"  验：[manual] 人工确认",
				"### 回归保障（旧功能没坏）",
				"1. `go test ./...` → rc=0",
			},
			wantFunc:    true,
			wantRegress: true,
			wantItems:   1,
		},
		{
			name: "最靠前节名说了算",
			lines: []string{
				"## 回归保障与功能验收",
				"- A1 直译 R1：回归节里的条目不解析",
				"  验：[manual] x",
			},
			wantRegress: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ParseString(docText(c.lines...))
			if d.HasReqSection != c.wantReq || d.HasFuncSection != c.wantFunc || d.HasRegression != c.wantRegress {
				t.Fatalf("节标志不符: req=%v func=%v regress=%v（want %v %v %v）",
					d.HasReqSection, d.HasFuncSection, d.HasRegression, c.wantReq, c.wantFunc, c.wantRegress)
			}
			if len(d.Items) != c.wantItems {
				t.Fatalf("条目数=%d want %d: %#v", len(d.Items), c.wantItems, d.Items)
			}
			if len(d.Problems) != c.wantProblems {
				t.Fatalf("文件级问题=%v want %d", d.Problems, c.wantProblems)
			}
		})
	}
}

func TestParseProblems(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		check func(t *testing.T, d *Doc)
	}{
		{
			name: "缺验行且下一行仍按条目解析",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：漏了验行",
				"- A2 存疑 R2：正常条目",
				"  验：[manual] 人工确认",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 2 {
					t.Fatalf("条目数=%d want 2", len(d.Items))
				}
				a1, a2 := d.Items[0], d.Items[1]
				if len(a1.Problems) != 1 || !strings.Contains(a1.Problems[0], "第 2 行：A1 缺验行") ||
					!strings.Contains(a1.Problems[0], "验：[auto]") {
					t.Fatalf("A1 缺验行问题不符: %v", a1.Problems)
				}
				if a2.Mode != "manual" || a2.Manual != "人工确认" || len(a2.Problems) != 0 {
					t.Fatalf("下一条目应照常解析: %#v", a2)
				}
				if len(d.Problems) != 0 {
					t.Fatalf("文件级问题应为空: %v", d.Problems)
				}
			},
		},
		{
			name: "缺验行到文件尾",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：没有验行",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					!strings.Contains(d.Items[0].Problems[0], "第 2 行：A1 缺验行") {
					t.Fatalf("文件尾缺验行未记录: %#v", d.Items)
				}
			},
		},
		{
			name: "孤立验行",
			lines: []string{
				"## 功能验收",
				"  验：[auto] `echo ok` → rc=0",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 0 {
					t.Fatalf("不应产生条目: %#v", d.Items)
				}
				if len(d.Problems) != 1 || d.Problems[0] != "第 2 行：验行前没有条目首行" {
					t.Fatalf("孤立验行问题不符: %v", d.Problems)
				}
			},
		},
		{
			name: "期望写法不认识",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：写法错",
				"  验：[auto] `echo ok` → rc=0 且 成功就行",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 {
					t.Fatalf("条目数=%d want 1", len(d.Items))
				}
				it := d.Items[0]
				if len(it.Problems) != 1 || !strings.Contains(it.Problems[0], "第 3 行：期望写法不认识：成功就行") {
					t.Fatalf("未知期望问题不符: %v", it.Problems)
				}
				if !reflect.DeepEqual(it.Expects, []Expect{{Kind: "rc", RC: 0}}) {
					t.Fatalf("合法子句应保留: %#v", it.Expects)
				}
			},
		},
		{
			name: "条目首行不合法",
			lines: []string{
				"## 功能验收",
				"- A1 直译R1：缺少空格",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 0 {
					t.Fatalf("非法首行不应产生条目: %#v", d.Items)
				}
				want := "第 2 行：条目格式不合法，应为 `- A1 直译 R1：<能看到什么>`"
				if len(d.Problems) != 1 || d.Problems[0] != want {
					t.Fatalf("问题=%v want [%s]", d.Problems, want)
				}
			},
		},
		{
			name: "编号重复",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：第一条",
				"  验：[manual] 一条",
				"- A1 存疑 R2：第二条",
				"  验：[manual] 二条",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 2 {
					t.Fatalf("条目数=%d want 2", len(d.Items))
				}
				if len(d.Problems) != 1 || d.Problems[0] != "A1 重复出现（第 4 行）" {
					t.Fatalf("重复编号问题不符: %v", d.Problems)
				}
			},
		},
		{
			name: "需求点编号重复",
			lines: []string{
				"## 需求点",
				"- [ ] R1 需求甲",
				"- [ ] R1 需求乙",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Reqs) != 2 {
					t.Fatalf("需求点数=%d want 2", len(d.Reqs))
				}
				if len(d.Problems) != 1 || d.Problems[0] != "R1 重复出现（第 3 行）" {
					t.Fatalf("需求点重复编号问题不符: %v", d.Problems)
				}
			},
		},
		{
			name: "auto命令行空",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：空命令",
				"  验：[auto] `   ` → rc=0",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					!strings.Contains(d.Items[0].Problems[0], "auto 验行命令为空") {
					t.Fatalf("空命令问题未记录: %#v", d.Items)
				}
			},
		},
		{
			name: "manual说明为空",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：空说明",
				"  验：[manual]   ",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					!strings.Contains(d.Items[0].Problems[0], "manual 验行说明为空") {
					t.Fatalf("空 manual 说明问题未记录: %#v", d.Items)
				}
			},
		},
		{
			name: "contains空子串",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：空子串",
				"  验：[auto] `echo x` → contains \"\"",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					d.Items[0].Problems[0] != "第 3 行：期望写法不认识：contains \"\"（子串不能为空）" {
					t.Fatalf("空子串问题不符: %#v", d.Items)
				}
			},
		},
		{
			name: "lacks空子串",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：空子串",
				"  验：[auto] `echo x` → lacks \"\"",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					d.Items[0].Problems[0] != "第 3 行：期望写法不认识：lacks \"\"（子串不能为空）" {
					t.Fatalf("空子串问题不符: %#v", d.Items)
				}
			},
		},
		{
			name: "rc负数不合法",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：负退出码",
				"  验：[auto] `true` → rc=-1",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					d.Items[0].Problems[0] != "第 3 行：期望写法不认识：rc=-1" {
					t.Fatalf("rc=-1 问题不符: %#v", d.Items)
				}
			},
		},
		{
			name: "rc正号不合法",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：正号退出码",
				"  验：[auto] `true` → rc=+3",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					d.Items[0].Problems[0] != "第 3 行：期望写法不认识：rc=+3" {
					t.Fatalf("rc=+3 问题不符: %#v", d.Items)
				}
			},
		},
		{
			name: "rc溢出int不合法",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：超大退出码",
				"  验：[auto] `true` → rc=99999999999999999999",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					!strings.Contains(d.Items[0].Problems[0], "期望写法不认识：rc=99999999999999999999") {
					t.Fatalf("rc 溢出问题不符: %#v", d.Items)
				}
			},
		},
		{
			name: "条目描述为空",
			lines: []string{
				"## 功能验收",
				"- A1 直译 R1：",
				"  验：[manual] 人工确认",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Items) != 1 || len(d.Items[0].Problems) != 1 ||
					d.Items[0].Problems[0] != "第 2 行：A1 没写做成后能看到什么" {
					t.Fatalf("空描述问题不符: %#v", d.Items)
				}
			},
		},
		{
			name: "需求点格式不合法含缩进",
			lines: []string{
				"## 需求点",
				"- 普通说明",
				"  - [ ] r1 小写",
				"- ",
				"- [ ] R1 正常需求",
			},
			check: func(t *testing.T, d *Doc) {
				if len(d.Reqs) != 1 || d.Reqs[0].ID != "R1" {
					t.Fatalf("正常需求点应解析: %#v", d.Reqs)
				}
				if len(d.Problems) != 3 ||
					d.Problems[0] != "第 2 行：需求点格式不合法，应为 `- [ ] R1 <一句话>`" ||
					d.Problems[1] != "第 3 行：需求点格式不合法，应为 `- [ ] R1 <一句话>`" ||
					d.Problems[2] != "第 4 行：需求点格式不合法，应为 `- [ ] R1 <一句话>`" {
					t.Fatalf("需求点格式问题不符: %v", d.Problems)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.check(t, ParseString(docText(c.lines...)))
		})
	}
}

func TestParseExpectSplitting(t *testing.T) {
	cases := []struct {
		name    string
		verify  string
		want    []Expect
		problem string
	}{
		{
			name:   "且分隔",
			verify: "验：[auto] `echo ok` → rc=0 且 contains \"ok\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "ok"}},
		},
		{
			name:    "且结尾悬空",
			verify:  "验：[auto] `echo ok` → rc=0 且",
			problem: "缺一个条件",
		},
		{
			name:    "且开头悬空",
			verify:  "验：[auto] `echo ok` → 且 contains \"ok\"",
			problem: "缺一个条件",
		},
		{
			name:    "and结尾悬空",
			verify:  "验：[auto] `echo ok` → contains \"ok\" and",
			problem: "缺一个条件",
		},
		{
			name:    "分号结尾悬空",
			verify:  "验：[auto] `echo ok` → rc=0;",
			problem: "缺一个条件",
		},
		{
			name:   "分隔符后带空白再接条件不算悬空",
			verify: "验：[auto] `echo ok` → rc=0 且 contains \"ok\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "ok"}},
		},
		{
			name:   "分号分隔",
			verify: "验：[auto] `echo bad` → rc=0; lacks \"error\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "lacks", Sub: "error"}},
		},
		{
			name:   "and分隔",
			verify: "验：[auto] `echo ok` → contains \"ok\" and rc=0",
			want:   []Expect{{Kind: "contains", Sub: "ok"}, {Kind: "rc", RC: 0}},
		},
		{
			name:   "全角分号分隔",
			verify: "验：[auto] `echo ok` → empty；rc=1",
			want:   []Expect{{Kind: "empty"}, {Kind: "rc", RC: 1}},
		},
		{
			name:   "ascii箭头",
			verify: "验：[auto] `echo ok` -> contains \"ok\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "ok"}},
		},
		{
			name:   "省略期望默认rc0",
			verify: "验：[auto] `echo ok`",
			want:   []Expect{{Kind: "rc", RC: 0}},
		},
		{
			name:   "子串内分隔符不切",
			verify: "验：[auto] `echo` → contains \"a; b\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "a; b"}},
		},
		{
			name:   "空白相邻子句切分",
			verify: "验：[auto] `go test` → rc=0 contains \"ok\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "ok"}},
		},
		{
			name:   "全角分号两侧空白可选",
			verify: "验：[auto] `echo ok` → rc=0； contains \"x\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "x"}},
		},
		{
			name:   "半角分号紧贴子句",
			verify: "验：[auto] `echo ok` → rc=0;contains \"x\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "x"}},
		},
		{
			name:   "且两侧多空白",
			verify: "验：[auto] `echo ok` → rc=0  且  contains \"x\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "x"}},
		},
		{
			name:   "且左侧无空白",
			verify: "验：[auto] `echo ok` → rc=0且 contains \"x\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "x"}},
		},
		{
			name:   "引号内且分号and不切",
			verify: "验：[auto] `echo` → contains \"a;b且c and d\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "a;b且c and d"}},
		},
		{
			name:   "重复分隔符不产生空子句",
			verify: "验：[auto] `echo ok` → rc=0;;contains \"x\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "x"}},
		},
		{
			name:   "无rc子句自动前置rc0且保留其余顺序",
			verify: "验：[auto] `echo` → contains \"x\"；lacks \"y\"",
			want:   []Expect{{Kind: "rc", RC: 0}, {Kind: "contains", Sub: "x"}, {Kind: "lacks", Sub: "y"}},
		},
		{
			name:   "显式rc127不与默认rc0重复",
			verify: "验：[auto] `echo` → rc=127 且 contains \"not found\"",
			want:   []Expect{{Kind: "rc", RC: 127}, {Kind: "contains", Sub: "not found"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ParseString(docText("## 功能验收", "- A1 直译 R1：x", "  "+c.verify))
			if len(d.Items) != 1 {
				t.Fatalf("条目数=%d want 1", len(d.Items))
			}
			it := d.Items[0]
			if c.problem != "" {
				if len(it.Problems) != 1 || !strings.Contains(it.Problems[0], c.problem) {
					t.Fatalf("应报一条问题含 %q，实际 %v", c.problem, it.Problems)
				}
				return
			}
			if len(it.Problems) != 0 {
				t.Fatalf("不应有问题: %v", it.Problems)
			}
			if !reflect.DeepEqual(it.Expects, c.want) {
				t.Fatalf("Expects=%#v want %#v", it.Expects, c.want)
			}
		})
	}
}

func TestParseRequirementSource(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantText   string
		wantSource string
	}{
		{"全角括号", "- [ ] R1 做A（来源：用户原话「做A」）", "做A", "用户原话「做A」"},
		{"半角括号", "- [ ] R2 做B (来源：模型解读-待确认)", "做B", "模型解读-待确认"},
		{"无来源", "- [ ] R3 做C", "做C", ""},
		{"大写X勾选", "- [X] R4 做D（来源：用户）", "做D", "用户"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ParseString(docText("## 需求点", c.line))
			if len(d.Reqs) != 1 {
				t.Fatalf("需求点数=%d want 1", len(d.Reqs))
			}
			r := d.Reqs[0]
			if r.Text != c.wantText || r.Source != c.wantSource || r.Line != 2 {
				t.Fatalf("需求点=%#v want text=%q source=%q line=2", r, c.wantText, c.wantSource)
			}
		})
	}
}

func TestParseExtraBucketDash(t *testing.T) {
	d := ParseString(docText(
		"## 功能验收",
		"- A1 补充 -：可选增强",
		"  验：[manual] 人工确认",
	))
	if len(d.Items) != 1 {
		t.Fatalf("条目数=%d want 1", len(d.Items))
	}
	it := d.Items[0]
	if it.Bucket != BucketExtra {
		t.Fatalf("Bucket=%q want %q", it.Bucket, BucketExtra)
	}
	if len(it.Refs) != 0 {
		t.Fatalf("补充桶 refs 应为空: %#v", it.Refs)
	}
	if it.Desc != "可选增强" || it.Mode != "manual" || it.Manual != "人工确认" {
		t.Fatalf("条目字段不符: %#v", it)
	}
}

func TestParseMissingSections(t *testing.T) {
	cases := []struct {
		name      string
		lines     []string
		wantReq   bool
		wantFunc  bool
		wantReqs  int
		wantItems int
	}{
		{
			name: "无需求点节",
			lines: []string{
				"# 计划",
				"## 功能验收",
				"- A1 直译 -：条目",
				"  验：[manual] 手检",
			},
			wantFunc:  true,
			wantItems: 1,
		},
		{
			name: "无功能验收节",
			lines: []string{
				"# 计划",
				"## 需求点",
				"- [ ] R1 有需求",
				"## 其它",
				"无关内容",
			},
			wantReq:  true,
			wantReqs: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := ParseString(docText(c.lines...))
			if d.HasReqSection != c.wantReq || d.HasFuncSection != c.wantFunc {
				t.Fatalf("节标志不符: req=%v func=%v（want %v %v）", d.HasReqSection, d.HasFuncSection, c.wantReq, c.wantFunc)
			}
			if len(d.Reqs) != c.wantReqs {
				t.Fatalf("需求点数=%d want %d", len(d.Reqs), c.wantReqs)
			}
			if len(d.Items) != c.wantItems {
				t.Fatalf("条目数=%d want %d", len(d.Items), c.wantItems)
			}
		})
	}
}

func TestParseTempFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "plan.md")
	content := docText(
		"## 需求点",
		"- [ ] R1 需求（来源：用户）",
		"",
		"## 功能验收",
		"- A1 直译 R1：做成了",
		"  验：[auto] `echo ok` → rc=0",
	)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := Parse(p)
	if err != nil {
		t.Fatalf("Parse 读临时文件失败: %v", err)
	}
	if !d.HasReqSection || !d.HasFuncSection || len(d.Reqs) != 1 || len(d.Items) != 1 {
		t.Fatalf("Parse 结果不符: %#v", d)
	}
	if d.Items[0].Cmd != "echo ok" {
		t.Fatalf("Cmd=%q want echo ok", d.Items[0].Cmd)
	}
}

func TestParseMissingFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "does-not-exist.md")
	d, err := Parse(p)
	if err == nil {
		t.Fatal("不存在的文件应返回 error")
	}
	if d != nil {
		t.Fatalf("出错时 doc 应为 nil，得 %#v", d)
	}
}

func TestReqSet(t *testing.T) {
	d := ParseString(docText("## 需求点", "- [ ] R1 a", "- [ ] R2 b"))
	set := d.ReqSet()
	if len(set) != 2 || !set["R1"] || !set["R2"] {
		t.Fatalf("ReqSet=%v", set)
	}
	var nilDoc *Doc
	if got := nilDoc.ReqSet(); len(got) != 0 {
		t.Fatalf("nil Doc ReqSet=%v", got)
	}
}

func TestHitWord(t *testing.T) {
	cases := []struct {
		name  string
		s     string
		words []string
		want  string
	}{
		{"英文大写不敏感", "执行 DEPLOY 到线上", SideEffectWords, "deploy"},
		{"英文混合大小写", "运行 Git Commit", SideEffectWords, "git commit"},
		{"英文带空格词", "然后 rm -rf", SideEffectWords, "rm"},
		{"git commit 双空格", "git  commit -m x", SideEffectWords, "git commit"},
		{"rm 后 Tab 分隔", "rm\t-rf tmp/x", SideEffectWords, "rm"},
		{"换行分隔压空格", "git\ncommit -m x", SideEffectWords, "git commit"},
		{"model 内 del 不命中", "echo model x", SideEffectWords, ""},
		{"warm 内 rm 不命中", "echo warm x", SideEffectWords, ""},
		{"路径中 deploy 命中", "scripts/deploy-e.cmd", SideEffectWords, "deploy"},
		{"rmdir 前缀不误判 rm", "rmdir x", SideEffectWords, "rmdir"},
		{"gofmt 不命中", "gofmt -l cmd/zb internal", SideEffectWords, ""},
		{"文件名 Deploy.ps1 命中", "Deploy.ps1", SideEffectWords, "deploy"},
		{"中文模糊词普通子串", "合理的设计", VagueWords, "合理"},
		{"中文命中", "这里大概可以", VagueWords, "大概"},
		{"中文虚词命中", "完全正常", DanglingWords, "正常"},
		{"占位符命中", "验：[auto] `<命令>` → rc=0", Placeholders, "<命令>"},
		{"未命中", "一切符合规格", VagueWords, ""},
		{"空词表", "任意文本", nil, ""},
		{"git format 前是等号不命中", "git log --format=%h -1", SideEffectWords, ""},
		{"docker --rm 前是横线不命中", "docker run --rm img", SideEffectWords, ""},
		{"qformat 前是字母不命中", "qformat x", SideEffectWords, ""},
		{"/bin/rm 命中", "/bin/rm x", SideEffectWords, "rm"},
		{"rm.exe 命中", "rm.exe x", SideEffectWords, "rm"},
		{"git rm 命中", "git rm x", SideEffectWords, "rm"},
		{"Format 大写词命中", "Format D:", SideEffectWords, "format"},
		{"uninstall-tool 命中", "uninstall-tool", SideEffectWords, "uninstall"},
		{"reinstall 命中", "reinstall pkg", SideEffectWords, "reinstall"},
		{"redeploy 命中", "redeploy app", SideEffectWords, "redeploy"},
		{"git clean 命中", "git clean -fd", SideEffectWords, "git clean"},
		{"git reset 命中", "git reset --hard", SideEffectWords, "git reset"},
		{"sed -i 命中", "sed -i s/a/b/ f", SideEffectWords, "sed -i"},
		{"unlink 命中", "unlink x", SideEffectWords, "unlink"},
		{"publish 命中", "publish pkg", SideEffectWords, "publish"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HitWord(c.s, c.words); got != c.want {
				t.Fatalf("HitWord(%q)=%q want %q", c.s, got, c.want)
			}
		})
	}
}
