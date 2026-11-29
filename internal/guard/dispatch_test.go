// dispatch-check 纯函数表驱动测试（批次 1）：三态（无引用放行/存在性违例/
// 新建标注放行）+ coder 系「先 Read」条款 + 提取器正斜杠/反斜杠/行标注。

package guard

import (
	"testing"
)

func TestExtractDispatchRefs(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		want   []DispatchRef // 按 Text/New 断言（Path 同步验证）
	}{
		{
			name:   "正斜杠单引用",
			prompt: "改 internal/guard/guard.go:87 的判定次序",
			want:   []DispatchRef{{Text: "internal/guard/guard.go:87", Path: "internal/guard/guard.go"}},
		},
		{
			name:   "反斜杠绝对路径",
			prompt: `见 F:\code\proj\cmd\zb\main.go:552 的 payload`,
			want:   []DispatchRef{{Text: `F:\code\proj\cmd\zb\main.go:552`, Path: `F:\code\proj\cmd\zb\main.go`}},
		},
		{
			name:   "同行新建标注豁免",
			prompt: "改 task/2026-11-03-新任务.md:1（新建）的批次清单",
			want:   []DispatchRef{{Text: "task/2026-11-03-新任务.md:1", Path: "task/2026-11-03-新任务.md", New: true}},
		},
		{
			name:   "新建: 前缀标注同行",
			prompt: "- 新建: internal/guard/x.go:1 写判定",
			want:   []DispatchRef{{Text: "internal/guard/x.go:1", Path: "internal/guard/x.go", New: true}},
		},
		{
			name:   "多行只豁免标注行",
			prompt: "改 a.go:1\n改 b.go:2（新建）",
			want: []DispatchRef{
				{Text: "a.go:1", Path: "a.go"},
				{Text: "b.go:2", Path: "b.go", New: true},
			},
		},
		{
			name:   "重复引用去重",
			prompt: "看 x.go:1 再看 x.go:1",
			want:   []DispatchRef{{Text: "x.go:1", Path: "x.go"}},
		},
		{
			name:   "无引用纯调研",
			prompt: "调研 guard 包的判定次序，给出结论",
			want:   nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExtractDispatchRefs(c.prompt)
			if len(got) != len(c.want) {
				t.Fatalf("引用数不符：want %d got %d（%v）", len(c.want), len(got), got)
			}
			for i, w := range c.want {
				if got[i].Text != w.Text || got[i].New != w.New || got[i].Path != w.Path {
					t.Fatalf("引用[%d] 不符：want %+v got %+v", i, w, got[i])
				}
			}
		})
	}
}

func TestCheckDispatch(t *testing.T) {
	cases := []struct {
		name    string
		in      DispatchInput
		wantBad int // 期望违例数
	}{
		{
			name: "无引用纯调研放行",
			in:   DispatchInput{Prompt: "调研 ECharts 溢出修复方案", SubagentType: "scout"},
		},
		{
			name: "引用存在且含 Read 放行",
			in: DispatchInput{
				Prompt:       "改 internal/guard/guard.go:87，先 Read 目标窗口",
				SubagentType: "coder",
				RefExists:    map[string]bool{"internal/guard/guard.go:87": true},
			},
		},
		{
			name: "引用不存在 deny",
			in: DispatchInput{
				Prompt:       "改 internal/guard/guard.go:999",
				SubagentType: "scout",
				RefExists:    map[string]bool{"internal/guard/guard.go:999": false},
			},
			wantBad: 1,
		},
		{
			name: "新建标注放行",
			in: DispatchInput{
				Prompt:       "写 internal/guard/x.go:1（新建）判定",
				SubagentType: "scout",
				RefExists:    map[string]bool{"internal/guard/x.go:1": false},
			},
		},
		{
			name: "coder 缺 Read 条款 deny",
			in: DispatchInput{
				Prompt:       "改 internal/guard/guard.go:87",
				SubagentType: "coder",
				RefExists:    map[string]bool{"internal/guard/guard.go:87": true},
			},
			wantBad: 1,
		},
		{
			name: "coder53 裸文件名缺 Read deny（无存在性违例）",
			in: DispatchInput{
				Prompt:       "改 main.go 的 payload 结构",
				SubagentType: "coder53",
			},
			wantBad: 1,
		},
		{
			name: "非 coder 系缺 Read 放行",
			in: DispatchInput{
				Prompt:       "读 internal/guard/guard.go:87 总结判定次序",
				SubagentType: "scout",
				RefExists:    map[string]bool{"internal/guard/guard.go:87": true},
			},
		},
		{
			name: "双违例聚合",
			in: DispatchInput{
				Prompt:       "改 a.go:1 与 b.go:2",
				SubagentType: "coder",
				RefExists:    map[string]bool{"a.go:1": false, "b.go:2": false},
			},
			wantBad: 3, // 两处不存在 + 缺 Read
		},
		{
			name: "SubagentType 大小写归一",
			in: DispatchInput{
				Prompt:       "改 main.go",
				SubagentType: "CODER",
			},
			wantBad: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CheckDispatch(c.in)
			if len(got) != c.wantBad {
				t.Fatalf("违例数不符：want %d got %d（%v）", c.wantBad, len(got), got)
			}
			if c.wantBad > 0 {
				if r := DispatchDenyReason(got); len([]rune(r)) > reasonMaxRunes {
					t.Fatalf("deny 文案超 reasonMaxRunes：%d", len([]rune(r)))
				}
			}
		})
	}
}
